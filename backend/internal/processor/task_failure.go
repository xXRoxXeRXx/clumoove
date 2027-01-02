package processor

import (
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/storage"
)

// maxTaskAttempts is how often a task may fail before it fails for good.
const maxTaskAttempts = 3

// connLossEscalationThreshold is the number of consecutive connection losses of
// a job after which the whole job is paused instead of retrying the task. The
// connection-recovery scheduler resumes it. This prevents one flaky endpoint
// from pausing every other task in flight.
const connLossEscalationThreshold = 3

// maxConnLossTaskAttempts caps how many times a single task may lose the
// connection before its job is paused. Without this cap a poisoned endpoint
// would be retried forever, because every other successful task resets the
// losses of the job.
const maxConnLossTaskAttempts = 3

// maxUncountedOutages caps how many database outages in a row a task may meet
// without using up an attempt. Each one can repeat a whole transfer, so a database
// that keeps failing for one task must not retry it forever.
const maxUncountedOutages = 5

// maxTokenRefreshes caps how many times in a row a task may be repeated with a
// refreshed token. A refresh does not use up an attempt, so without this cap a
// server that refuses every fresh token would be asked forever.
const maxTokenRefreshes = 3

// refreshedTokenMessage is stored on a task that waits for its retry with a
// refreshed OAuth token.
const refreshedTokenMessage = "OAuth access token rejected; refreshed token scheduled for retry"

// failureAction is what has to happen after a failed task.
type failureAction int

const (
	// actionFailTask fails the task for good. The job goes on.
	actionFailTask failureAction = iota
	// actionRetryTask runs the task again after RetryAfter.
	actionRetryTask
	// actionRefreshToken refreshes the OAuth token of RefreshRole and runs the
	// task again after RetryAfter. If the refresh fails, the job fails.
	actionRefreshToken
	// actionPauseJob pauses the job until the connection is back.
	actionPauseJob
	// actionWaitRateLimit pauses the job until the provider's temporary transfer
	// limit window has elapsed, without consuming the task's retry attempts.
	actionWaitRateLimit
	// actionFailJob stops the job, because its credentials are not accepted.
	actionFailJob
)

// taskFailure describes one failed attempt of a migration or sync task.
type taskFailure struct {
	// JobID identifies the migration or the sync job.
	JobID, TaskID string
	// SourceProvider and TargetProvider are empty if the job could not be loaded.
	SourceProvider, TargetProvider string
	SourceURL, TargetURL           string
	// Attempt is the 1-based number of the attempt that failed.
	Attempt int
	Err     error
}

type failureDecision struct {
	Action     failureAction
	RetryAfter time.Duration
	// RefreshRole is the side, "source" or "target", that rejected its token.
	RefreshRole string
	// FailJobErrorCode is an optional typed API error code recorded on the job
	// when Action == actionFailJob (e.g. IMAP_MAILBOX_FULL, IMAP_AUTH_FAILED).
	FailJobErrorCode string
	// ConnectionLost tells that the action follows from a connection loss.
	ConnectionLost bool
	// DatabaseOutage tells that our own database was not available. The attempt
	// does not count, because the task did nothing wrong.
	DatabaseOutage bool
}

// taskFailures decides what happens after a failed migration or sync task. It
// owns the counters of consecutive connection losses, which live as long as the
// worker process. Callers apply the decision to their own job states and report
// back how the work ended. The zero value is ready to use.
type taskFailures struct {
	mu sync.Mutex
	// jobLosses and taskLosses count separately, so that a single flaky task does
	// not pause its job at once, and failures for other reasons do not count.
	jobLosses, taskLosses map[string]int
	// taskOutages counts the database outages that a task met since it last ended.
	taskOutages map[string]int
	// taskRefreshes counts the token refreshes of a task since it last ended.
	taskRefreshes map[string]int
}

// decide returns what to do after a failure and counts a connection loss. The
// counters survive actionPauseJob until the caller confirms it with jobStopped,
// so the next loss tries again if the job could not be paused.
func (t *taskFailures) decide(f taskFailure) failureDecision {
	fromDatabase := isDatabaseError(f.Err)
	if fromDatabase && db.IsOutage(f.Err) {
		if outages := t.recordOutage(f.TaskID); outages <= maxUncountedOutages {
			return failureDecision{Action: actionRetryTask, RetryAfter: retryBackoff(outages), DatabaseOutage: true}
		}
	}
	if !fromDatabase && isNetworkError(f.Err) {
		jobLosses, taskLosses := t.recordConnectionLoss(f.JobID, f.TaskID)
		if jobLosses >= connLossEscalationThreshold || taskLosses >= maxConnLossTaskAttempts {
			return failureDecision{Action: actionPauseJob, ConnectionLost: true}
		}
		return failureDecision{Action: actionRetryTask, RetryAfter: retryBackoff(taskLosses), ConnectionLost: true}
	}
	if !fromDatabase && errors.Is(f.Err, storage.ErrIMAPRateLimit) {
		return failureDecision{Action: actionWaitRateLimit, RetryAfter: storage.IMAPRateLimitDelay(f.Err)}
	}
	if !fromDatabase && errors.Is(f.Err, storage.ErrIMAPMailboxFull) {
		return failureDecision{Action: actionFailJob, FailJobErrorCode: "IMAP_MAILBOX_FULL"}
	}
	if !fromDatabase && isAuthError(f.Err) {
		if f.SourceProvider == "" && f.TargetProvider == "" {
			// Without the job it is unknown whether a token refresh would help. Never
			// fail the whole job for that; the next attempt loads it again.
			return failureDecision{Action: actionRetryTask, RetryAfter: retryBackoff(f.Attempt)}
		}
		role := oauthAuthFailureRole(f.SourceProvider, f.SourceURL, f.TargetProvider, f.TargetURL, f.Err.Error())
		if role == "" || f.Attempt > maxTaskAttempts || t.recordRefresh(f.TaskID) > maxTokenRefreshes {
			code := ""
			if storage.IsMailProvider(f.SourceProvider) || storage.IsMailProvider(f.TargetProvider) {
				code = "IMAP_AUTH_FAILED"
			}
			return failureDecision{Action: actionFailJob, FailJobErrorCode: code}
		}
		return failureDecision{Action: actionRefreshToken, RetryAfter: retryBackoff(f.Attempt), RefreshRole: role}
	}
	if f.Attempt < maxTaskAttempts && !isPermanentTransferError(f.Err) {
		return failureDecision{Action: actionRetryTask, RetryAfter: retryDelay(f.Err, f.Attempt)}
	}
	t.taskEnded(f.TaskID)
	return failureDecision{Action: actionFailTask}
}

func (t *taskFailures) recordConnectionLoss(jobID, taskID string) (jobLosses, taskLosses int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.jobLosses == nil {
		t.jobLosses, t.taskLosses = map[string]int{}, map[string]int{}
	}
	t.jobLosses[jobID]++
	t.taskLosses[taskID]++
	return t.jobLosses[jobID], t.taskLosses[taskID]
}

func (t *taskFailures) recordOutage(taskID string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.taskOutages == nil {
		t.taskOutages = map[string]int{}
	}
	t.taskOutages[taskID]++
	return t.taskOutages[taskID]
}

func (t *taskFailures) recordRefresh(taskID string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.taskRefreshes == nil {
		t.taskRefreshes = map[string]int{}
	}
	t.taskRefreshes[taskID]++
	return t.taskRefreshes[taskID]
}

// taskSucceeded ends the loss streak of the task and of its job.
func (t *taskFailures) taskSucceeded(jobID, taskID string) { t.reset(jobID, taskID) }

// jobStopped forgets the losses after the job was paused or failed.
func (t *taskFailures) jobStopped(jobID, taskID string) { t.reset(jobID, taskID) }

func (t *taskFailures) reset(jobID, taskID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.jobLosses, jobID)
	delete(t.taskLosses, taskID)
	delete(t.taskOutages, taskID)
	delete(t.taskRefreshes, taskID)
}

// taskEnded forgets a task that was skipped or failed for good. That does not
// prove that the connection works, so the losses of the job stay.
func (t *taskFailures) taskEnded(taskID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.taskLosses, taskID)
	delete(t.taskOutages, taskID)
	delete(t.taskRefreshes, taskID)
}

// retryBackoff returns the exponential-backoff delay for the given 1-based attempt,
// using the standard 10×3^(attempt-1) schedule (10s, 30s, 90s), capped at 90s.
func retryBackoff(attempt int) time.Duration {
	switch attempt {
	case 1:
		return 10 * time.Second
	case 2:
		return 30 * time.Second
	default:
		return 90 * time.Second
	}
}

// retryDelay respects a provider's explicit rate-limit window while retaining
// the standard retry floor for all other transient failures.
func retryDelay(err error, attempt int) time.Duration {
	delay := retryBackoff(attempt)
	var retryAfterErr *storage.RetryAfterError
	if errors.As(err, &retryAfterErr) && retryAfterErr.After > delay {
		return retryAfterErr.After
	}
	return delay
}

// isAuthError reports whether a provider rejected the credentials. Google API
// errors expose their text rather than storage.ErrAuth.
func isAuthError(err error) bool {
	errText := err.Error()
	return errors.Is(err, storage.ErrAuth) ||
		strings.Contains(errText, "authError") ||
		strings.Contains(errText, "Invalid Credentials") ||
		strings.Contains(errText, "invalid authentication credentials")
}

// oauthAuthFailureRole identifies which OAuth side rejected the transfer. The
// wrapped transfer errors retain source/target context, so a valid credential
// on the other side is never rotated unnecessarily.
func oauthAuthFailureRole(sourceProvider, sourceURL, targetProvider, targetURL, errText string) string {
	errText = strings.ToLower(errText)
	sourceOAuth := oauth.UsesOAuth(sourceProvider, sourceURL)
	targetOAuth := oauth.UsesOAuth(targetProvider, targetURL)
	switch {
	case sourceOAuth && strings.Contains(errText, "source"):
		return "source"
	case targetOAuth && strings.Contains(errText, "target"):
		return "target"
	case sourceOAuth && !targetOAuth:
		return "source"
	case targetOAuth && !sourceOAuth:
		return "target"
	default:
		return ""
	}
}

// isPermanentTransferError centralizes provider errors which cannot succeed on
// retry. Prefer typed errors where providers expose them; the remaining legacy
// API strings are kept in one place until those providers gain sentinels.
func isPermanentTransferError(err error) bool {
	if errors.Is(err, oauth.ErrRefreshTokenInvalid) ||
		errors.Is(err, storage.ErrUnsupportedResourceType) ||
		errors.Is(err, storage.ErrPathEscapesRoot) ||
		errors.Is(err, storage.ErrPermanentTransfer) {
		return true
	}
	errText := strings.ToLower(err.Error())
	for _, marker := range []string{
		"exportsizelimitexceeded", "badrequest", "conversion is not supported",
		"filenotdownloadable", "only files with binary content can be downloaded",
		"too large to be exported", "notfound", "filenotfound", "not supported by",
		"path escapes storage root",
	} {
		if strings.Contains(errText, marker) {
			return true
		}
	}
	return false
}

// isNetworkError reports whether a connection was lost. It cannot tell to whom, so
// check isDatabaseError first.
func isNetworkError(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, storage.ErrServerUnreachable) {
		return true
	}

	// Direct type assertions
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}

	errStr := strings.ToLower(err.Error())
	return strings.Contains(errStr, "connection refused") ||
		strings.Contains(errStr, "connection reset") ||
		strings.Contains(errStr, "no such host") ||
		strings.Contains(errStr, "i/o timeout") ||
		strings.Contains(errStr, "broken pipe") ||
		strings.Contains(errStr, "handshake failure") ||
		strings.Contains(errStr, "http2: server sent goaway")
}
