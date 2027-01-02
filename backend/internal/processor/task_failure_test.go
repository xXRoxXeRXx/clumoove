package processor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"backend/internal/db"
	"backend/internal/queue"
	"backend/internal/storage"
)

var errTestConnectionLost = &net.OpError{Op: "dial", Err: errors.New("connection refused")}

func TestTaskFailureDecision(t *testing.T) {
	type loss struct{ job, task string }
	authErr := fmt.Errorf("upload to target failed: %w", storage.ErrAuth)
	tests := []struct {
		name           string
		earlier        []loss
		source, target string
		attempt        int
		err            error
		want           failureDecision
	}{
		{name: "first ordinary failure", attempt: 1, err: errors.New("hiccup"), want: failureDecision{Action: actionRetryTask, RetryAfter: 10 * time.Second}},
		{name: "second ordinary failure", attempt: 2, err: errors.New("hiccup"), want: failureDecision{Action: actionRetryTask, RetryAfter: 30 * time.Second}},
		{name: "last ordinary failure", attempt: 3, err: errors.New("hiccup"), want: failureDecision{Action: actionFailTask}},
		{name: "longer wait asked by the provider", attempt: 1, err: &storage.RetryAfterError{After: time.Minute}, want: failureDecision{Action: actionRetryTask, RetryAfter: time.Minute}},
		{name: "shorter wait asked by the provider", attempt: 1, err: &storage.RetryAfterError{After: time.Second}, want: failureDecision{Action: actionRetryTask, RetryAfter: 10 * time.Second}},
		{name: "permanent error", attempt: 1, err: fmt.Errorf("blocked: %w", storage.ErrPermanentTransfer), want: failureDecision{Action: actionFailTask}},

		{name: "first connection loss", attempt: 1, err: errTestConnectionLost, want: failureDecision{Action: actionRetryTask, RetryAfter: 10 * time.Second, ConnectionLost: true}},
		{name: "connection loss after other failures", attempt: 3, err: errTestConnectionLost, want: failureDecision{Action: actionRetryTask, RetryAfter: 10 * time.Second, ConnectionLost: true}},
		{name: "second connection loss of the task", earlier: []loss{{"job", "task"}}, attempt: 2, err: errTestConnectionLost, want: failureDecision{Action: actionRetryTask, RetryAfter: 30 * time.Second, ConnectionLost: true}},
		{name: "third connection loss of the job", earlier: []loss{{"job", "a"}, {"job", "b"}}, attempt: 1, err: errTestConnectionLost, want: failureDecision{Action: actionPauseJob, ConnectionLost: true}},
		{name: "third connection loss of the task alone", earlier: []loss{{"reset", "task"}, {"reset", "task"}}, attempt: 3, err: errTestConnectionLost, want: failureDecision{Action: actionPauseJob, ConnectionLost: true}},
		{name: "unreachable mail server", attempt: 1, err: fmt.Errorf("append: %w", storage.ErrServerUnreachable), want: failureDecision{Action: actionRetryTask, RetryAfter: 10 * time.Second, ConnectionLost: true}},
		{name: "connection losses of another job", earlier: []loss{{"other", "a"}, {"other", "b"}}, attempt: 1, err: errTestConnectionLost, want: failureDecision{Action: actionRetryTask, RetryAfter: 10 * time.Second, ConnectionLost: true}},

		{name: "rejected password", source: "nextcloud", target: "nextcloud", attempt: 1, err: authErr, want: failureDecision{Action: actionFailJob}},
		{name: "rejected token of the target", source: "nextcloud", target: "onedrive", attempt: 1, err: authErr, want: failureDecision{Action: actionRefreshToken, RetryAfter: 10 * time.Second, RefreshRole: "target"}},
		{name: "rejected token on the last attempt", source: "nextcloud", target: "onedrive", attempt: 3, err: authErr, want: failureDecision{Action: actionRefreshToken, RetryAfter: 90 * time.Second, RefreshRole: "target"}},
		{name: "rejected token after the last attempt", source: "nextcloud", target: "onedrive", attempt: 4, err: authErr, want: failureDecision{Action: actionFailJob}},
		{name: "authentication error of a job that could not be loaded", attempt: 1, err: authErr, want: failureDecision{Action: actionRetryTask, RetryAfter: 10 * time.Second}},
		{name: "the same after the last attempt", attempt: 4, err: authErr, want: failureDecision{Action: actionRetryTask, RetryAfter: 90 * time.Second}},
		{name: "Google authError", source: "nextcloud", target: "nextcloud", attempt: 1, err: errors.New("googleapi: authError"), want: failureDecision{Action: actionFailJob}},
		{name: "Google Invalid Credentials", source: "nextcloud", target: "nextcloud", attempt: 1, err: errors.New("googleapi: Invalid Credentials"), want: failureDecision{Action: actionFailJob}},
		{name: "Google invalid authentication credentials", source: "nextcloud", target: "nextcloud", attempt: 1, err: errors.New("Request had invalid authentication credentials."), want: failureDecision{Action: actionFailJob}},
		{name: "IMAP provider rate limit pauses migration without failing", source: "gmail", target: "imap", attempt: 1, err: fmt.Errorf("%w: %w", storage.ErrIMAPRateLimit, &storage.RetryAfterError{After: 2 * time.Hour}), want: failureDecision{Action: actionWaitRateLimit, RetryAfter: 2 * time.Hour}},
		{name: "IMAP mailbox full fails job with typed code", source: "imap", target: "imap", attempt: 1, err: storage.ErrIMAPMailboxFull, want: failureDecision{Action: actionFailJob, FailJobErrorCode: "IMAP_MAILBOX_FULL"}},
		{name: "IMAP invalid credentials fails job with typed code", source: "imap", target: "imap", attempt: 1, err: storage.ErrIMAPAuth, want: failureDecision{Action: actionFailJob, FailJobErrorCode: "IMAP_AUTH_FAILED"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var failures taskFailures
			for _, l := range tt.earlier {
				failures.recordConnectionLoss(l.job, l.task)
			}
			got := failures.decide(taskFailure{
				JobID: "job", TaskID: "task", SourceProvider: tt.source, TargetProvider: tt.target,
				Attempt: tt.attempt, Err: tt.err,
			})
			if got != tt.want {
				t.Fatalf("decide() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestRepeatedTokenRefreshStopsTheJob(t *testing.T) {
	// A refresh gives the attempt back, so the attempt number never grows.
	failure := taskFailure{JobID: "job", TaskID: "task", SourceProvider: "gmail", SourceURL: "oauth://gmail", TargetProvider: "imap", TargetURL: "imaps://mail.example.test", Attempt: 1,
		Err: fmt.Errorf("source: %w", storage.ErrIMAPAuth)}
	var failures taskFailures
	for i := 1; i <= maxTokenRefreshes; i++ {
		if got := failures.decide(failure); got.Action != actionRefreshToken {
			t.Fatalf("refresh %d: action = %v, want a token refresh", i, got.Action)
		}
	}
	if got := failures.decide(failure); got.Action != actionFailJob || got.FailJobErrorCode != "IMAP_AUTH_FAILED" {
		t.Fatalf("after %d refreshes: decide() = %+v, want the job to fail with IMAP_AUTH_FAILED", maxTokenRefreshes, got)
	}
	failures.taskSucceeded("job", "task")
	if got := failures.decide(failure); got.Action != actionRefreshToken {
		t.Fatalf("after a success: action = %v, want a token refresh", got.Action)
	}
}

func TestConnectionLossCounters(t *testing.T) {
	tests := []struct {
		name              string
		event             func(*taskFailures)
		wantJob, wantTask int
	}{
		{"success", func(f *taskFailures) { f.taskSucceeded("job", "task") }, 0, 0},
		{"stopped job", func(f *taskFailures) { f.jobStopped("job", "task") }, 0, 0},
		{"skipped task", func(f *taskFailures) { f.taskEnded("task") }, 2, 0},
		{"task failed for good", func(f *taskFailures) {
			f.decide(taskFailure{JobID: "job", TaskID: "task", Attempt: 3, Err: errors.New("broken")})
		}, 2, 0},
		{"task to be retried", func(f *taskFailures) {
			f.decide(taskFailure{JobID: "job", TaskID: "task", Attempt: 1, Err: errors.New("hiccup")})
		}, 2, 2},
		{"pause that is not confirmed", func(f *taskFailures) {
			f.decide(taskFailure{JobID: "job", TaskID: "task", Attempt: 3, Err: errTestConnectionLost})
		}, 3, 3},
		{"success of another job", func(f *taskFailures) { f.taskSucceeded("other", "other-task") }, 2, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var failures taskFailures
			failures.recordConnectionLoss("job", "task")
			failures.recordConnectionLoss("job", "task")
			tt.event(&failures)
			if job, task := failures.jobLosses["job"], failures.taskLosses["task"]; job != tt.wantJob || task != tt.wantTask {
				t.Fatalf("losses = job %d, task %d; want %d, %d", job, task, tt.wantJob, tt.wantTask)
			}
		})
	}
}

func TestOAuthAuthFailureRole(t *testing.T) {
	tests := []struct {
		name, source, sourceURL, target, targetURL, err, want string
	}{
		{"onedrive source download", "onedrive", "oauth://onedrive", "nextcloud", "", "failed to download from source: onedrive download: authentication failed", "source"},
		{"onedrive target upload", "nextcloud", "", "onedrive", "oauth://onedrive", "upload to target failed: onedrive upload: authentication failed", "target"},
		{"only oauth side without direction", "onedrive", "oauth://onedrive", "nextcloud", "", "authentication failed", "source"},
		{"ambiguous two oauth sides", "onedrive", "oauth://onedrive", "dropbox", "oauth://dropbox", "authentication failed", ""},
		{"gmail oauth source", "gmail", "oauth://gmail", "imap", "imaps://mail.example.test:993", "source: imap authentication failed", "source"},
		{"gmail app password source is not oauth", "gmail", "imaps://imap.gmail.com:993", "imap", "imaps://mail.example.test:993", "source: imap authentication failed", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := oauthAuthFailureRole(tt.source, tt.sourceURL, tt.target, tt.targetURL, tt.err); got != tt.want {
				t.Fatalf("oauthAuthFailureRole() = %q, want %q", got, tt.want)
			}
		})
	}
}

type pauseFailMigrations struct{ stubMigrationStore }

func (pauseFailMigrations) GetMigration(id string) (*db.Migration, error) {
	return &db.Migration{ID: id, Status: "RUNNING"}, nil
}
func (pauseFailMigrations) PauseMigrationForConnectionLoss(context.Context, string) (bool, error) {
	return false, errors.New("database is down")
}

type pauseFailSyncs struct{ failureFakeSyncs }

func (*pauseFailSyncs) UpdateSyncJobStatusForGeneration(context.Context, string, int, string, *string) error {
	return errors.New("database is down")
}

func TestFailedPauseIsLoggedAndTriedAgain(t *testing.T) {
	syncs := &pauseFailSyncs{failureFakeSyncs{job: newSyncFailureJob("RUNNING")}}
	p, err := NewProcessor(Config{
		WorkerID: "w-test", Migrations: pauseFailMigrations{}, Syncs: syncs,
		Tasks:      &failureFakeTasks{task: newSyncFailureTask()},
		MaxThreads: 1, ProviderSlots: make(chan struct{}, 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, jobID string
		fail        func()
	}{
		{"migration", "mig-1", func() {
			p.handleTaskFailure(context.Background(), &queue.Payload{MigrationID: "mig-1", TaskID: "task-1", ClaimEpoch: 4}, errTestConnectionLost)
		}},
		{"sync job", "sync-1", func() {
			p.handleSyncTaskFailure(context.Background(), syncFailurePayload(), errTestConnectionLost)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logged bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logged)
			defer log.SetOutput(previous)
			for i := 1; i < connLossEscalationThreshold; i++ {
				p.failures.recordConnectionLoss(tt.jobID, "other-task")
			}
			for range 2 {
				logged.Reset()
				synctest.Test(t, func(*testing.T) { tt.fail() })
				if want := "Failed to pause " + tt.name + " " + tt.jobID; !strings.Contains(logged.String(), want) {
					t.Fatalf("log = %q, want it to contain %q", logged.String(), want)
				}
			}
		})
	}
}

type unloadableMigrations struct{ stubMigrationStore }

func (unloadableMigrations) GetMigration(string) (*db.Migration, error) {
	return nil, errors.New("database is down")
}

type retryRecordingTasks struct {
	failureFakeTasks
	updated []db.Task
}

func (r *retryRecordingTasks) UpdateClaimedTaskStatus(_ context.Context, task *db.Task) error {
	r.updated = append(r.updated, *task)
	return nil
}

// The stub stores panic if the handler tries to fail the job.
func TestAuthenticationErrorRetriesTheTaskIfTheJobCannotBeLoaded(t *testing.T) {
	syncs := &failureFakeSyncs{jobErr: errors.New("database is down")}
	tasks := &retryRecordingTasks{failureFakeTasks: failureFakeTasks{task: newSyncFailureTask()}}
	p, err := NewProcessor(Config{
		WorkerID: "w-test", Migrations: unloadableMigrations{}, Syncs: syncs, Tasks: tasks,
		MaxThreads: 1, ProviderSlots: make(chan struct{}, 1),
	})
	if err != nil {
		t.Fatal(err)
	}

	p.handleTaskFailure(context.Background(), &queue.Payload{MigrationID: "mig-1", TaskID: "task-1", ClaimEpoch: 4}, storage.ErrAuth)
	if len(tasks.updated) != 1 || tasks.updated[0].Status != "FAILED" || !tasks.updated[0].NextRetryAt.Valid {
		t.Errorf("migration task updates = %+v, want one scheduled retry", tasks.updated)
	}

	p.handleSyncTaskFailure(context.Background(), syncFailurePayload(), storage.ErrAuth)
	requireCalls(t, syncs.calls, "claimed:FAILED")
	if !syncs.claimed[0].NextRetryAt.Valid {
		t.Error("the sync task has no retry time")
	}
}
