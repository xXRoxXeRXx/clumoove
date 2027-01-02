package processor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"backend/internal/claim"
	"backend/internal/db"
	"backend/internal/queue"
	"backend/internal/sanitize"
)

// handleTaskFailure owns all terminal and retry outcomes for a claimed
// migration task. Transfer execution returns an error; this stage applies the
// decision of taskFailures to the durable task and migration state while
// preserving the claim-epoch fence. An outage of the database is waited out, see
// outcomeRecorder.
func (p *Processor) handleTaskFailure(ctx context.Context, payload *queue.Payload, procErr error) {
	outcome := newOutcomeRecorder()
	task, ok := p.loadFailedTask(ctx, outcome, payload)
	if !ok {
		return
	}

	mig, migErr := p.migrations.GetMigration(payload.MigrationID)
	if migErr == nil && mig.Status == "CANCELLED" {
		processorLogf("[Worker %s] Task %s aborted (Migration cancelled).\n", p.workerID, payload.TaskID)
		task.Status = "CANCELLED"
		if err := p.recordMigrationTask(ctx, outcome, task); err != nil {
			processorLogf("[Worker %s] Failed to mark cancelled task %s: %v", p.workerID, task.ID, err)
		}
		return
	}

	claimLost := errors.Is(procErr, claim.ErrLost)
	if claimLost || errors.Is(procErr, context.Canceled) || ctx.Err() != nil {
		// Without the claim this has no effect if another worker already has the task.
		reason := "Shutdown detected"
		if claimLost {
			reason = "Claim lost"
		}
		p.requeueMigrationTask(ctx, outcome, task, reason)
		return
	}

	task.Attempts++
	task.ErrorMessage = sql.NullString{String: sanitize.SanitizeError(procErr.Error()), Valid: true}
	if code := mailErrorCode(procErr); code != "" {
		task.ErrorMessage.String = code
	}
	failure := taskFailure{JobID: payload.MigrationID, TaskID: task.ID, Attempt: task.Attempts, Err: procErr}
	if migErr == nil {
		failure.SourceProvider, failure.TargetProvider = mig.SourceProvider, mig.TargetProvider
		failure.SourceURL, failure.TargetURL = mig.SourceURL, mig.TargetURL
	}
	decision := p.failures.decide(failure)
	if decision.DatabaseOutage {
		processorLogf("[Worker %s] Database outage interrupted task %s: %v", p.workerID, task.ID, procErr)
		task.Attempts--
		task.ErrorMessage = sql.NullString{String: databaseOutageMessage, Valid: true}
	}
	if decision.ConnectionLost {
		processorLogf("[Worker %s] Connection loss detected on task %s (migration %s): %v\n", p.workerID, task.ID, payload.MigrationID, procErr)
	}

	switch decision.Action {
	case actionRetryTask:
		p.retryMigrationTask(ctx, outcome, task, decision.RetryAfter)
	case actionRefreshToken:
		if _, err := p.tokenRefresher().ForceRefreshMigrationToken(ctx, mig, decision.RefreshRole); err != nil {
			processorLogf("[Worker %s] OAuth 401 recovery refresh failed for task %s (migration %s, %s): %v\n", p.workerID, task.ID, payload.MigrationID, decision.RefreshRole, err)
			switch {
			case ctx.Err() != nil:
				task.Attempts--
				task.ErrorMessage = sql.NullString{}
				p.requeueMigrationTask(ctx, outcome, task, "Shutdown detected")
			case refreshFailedInDatabase(err):
				p.retryMigrationTask(ctx, outcome, task, decision.RetryAfter)
			default:
				p.failMigrationForAuthentication(ctx, outcome, payload, task)
			}
			return
		}
		processorLogf("[Worker %s] OAuth 401 for task %s (migration %s, %s) — refreshed token\n", p.workerID, task.ID, payload.MigrationID, decision.RefreshRole)
		task.Attempts--
		task.ErrorMessage = sql.NullString{String: refreshedTokenMessage, Valid: true}
		p.retryMigrationTask(ctx, outcome, task, decision.RetryAfter)
	case actionPauseJob:
		p.pauseMigrationForConnectionLoss(ctx, outcome, payload, task)
	case actionWaitRateLimit:
		task.Attempts--
		task.ErrorMessage = sql.NullString{}
		task.NextRetryAt = sql.NullTime{}
		p.pauseMigrationForRateLimit(ctx, outcome, payload, task, time.Now().Add(decision.RetryAfter))
	case actionFailJob:
		p.failMigrationForFatalError(ctx, outcome, payload, task, decision.FailJobErrorCode)
	case actionFailTask:
		task.Status = "FAILED"
		task.NextRetryAt = sql.NullTime{}
		if err := outcome.record(ctx, func(ctx context.Context) error {
			return p.migrations.UpdateMigrationTaskAndProgress(ctx, task, 1, 0, 0, 1, 0)
		}); err != nil {
			processorLogf("[Worker %s] Failed to record terminal failure for task %s: %v", p.workerID, task.ID, err)
		}
		if migErr == nil {
			p.reconcileFileManagerTransferIfDone(mig)
		}
		processorLogf("[Worker %s] Task %s failed permanently after %d attempts\n", p.workerID, task.ID, task.Attempts)
	}
}

func (p *Processor) recordMigrationTask(ctx context.Context, outcome *outcomeRecorder, task *db.Task) error {
	return outcome.record(ctx, func(ctx context.Context) error {
		return p.tasks.UpdateClaimedTaskStatus(ctx, task)
	})
}

// requeueMigrationTask releases an interrupted task without a failed attempt.
func (p *Processor) requeueMigrationTask(ctx context.Context, outcome *outcomeRecorder, task *db.Task, reason string) {
	processorLogf("[Worker %s] %s. Requeueing task %s...\n", p.workerID, reason, task.ID)
	task.Status = "PENDING"
	if err := p.recordMigrationTask(ctx, outcome, task); err != nil {
		processorLogf("[Worker %s] Failed to requeue task %s: %v", p.workerID, task.ID, err)
	}
}

func (p *Processor) retryMigrationTask(ctx context.Context, outcome *outcomeRecorder, task *db.Task, after time.Duration) {
	task.Status = "FAILED"
	task.NextRetryAt = sql.NullTime{Time: time.Now().Add(after), Valid: true}
	if err := p.recordMigrationTask(ctx, outcome, task); err != nil {
		processorLogf("[Worker %s] Failed to record retry state for task %s: %v", p.workerID, task.ID, err)
		return
	}
	processorLogf("[Worker %s] Task %s scheduled for retry in %ds (attempt %d)\n", p.workerID, task.ID, int(after.Seconds()), task.Attempts)
}

// pauseMigrationForConnectionLoss requeues the task only after the migration was
// paused. Unlike a sync pass, a migration may have been cancelled or paused by
// the user in the meantime, and then its task must not be touched. If the
// migration is still active, orphan recovery requeues the task.
func (p *Processor) pauseMigrationForConnectionLoss(ctx context.Context, outcome *outcomeRecorder, payload *queue.Payload, task *db.Task) {
	var paused bool
	err := outcome.recordForJob(ctx, func(ctx context.Context) (bool, error) {
		return p.tasks.HeartbeatTaskClaim(ctx, task.Lease())
	}, func(ctx context.Context, retry bool) (err error) {
		paused, err = p.migrations.PauseMigrationForConnectionLoss(ctx, payload.MigrationID)
		if err == nil && !paused && retry {
			// The attempt before may have paused it, although its answer was lost.
			mig, loadErr := p.migrations.GetMigration(payload.MigrationID)
			if loadErr != nil {
				return loadErr
			}
			paused = mig.Status == "PAUSED_CONNECTION_LOSS"
		}
		return err
	})
	if err != nil {
		processorLogf("[Worker %s] Failed to pause migration %s after connection loss: %v", p.workerID, payload.MigrationID, err)
		return
	}
	if !paused {
		processorLogf("[Worker %s] Did not pause migration %s after connection loss because its status changed", p.workerID, payload.MigrationID)
		return
	}
	p.failures.jobStopped(payload.MigrationID, task.ID)
	task.Status = "PENDING"
	if err := p.recordMigrationTask(ctx, outcome, task); err != nil {
		processorLogf("[Worker %s] Failed to requeue task %s after pausing migration: %v", p.workerID, task.ID, err)
	}
}

// pauseMigrationForRateLimit moves the migration into WAITING_RATE_LIMIT with
// resumeAfter and requeues the interrupted task to PENDING without consuming a
// retry attempt. If the migration was cancelled in the meantime, the task is
// left untouched.
func (p *Processor) pauseMigrationForRateLimit(ctx context.Context, outcome *outcomeRecorder, payload *queue.Payload, task *db.Task, resumeAfter time.Time) {
	var paused bool
	err := outcome.recordForJob(ctx, func(ctx context.Context) (bool, error) {
		return p.tasks.HeartbeatTaskClaim(ctx, task.Lease())
	}, func(ctx context.Context, retry bool) (err error) {
		paused, err = p.migrations.PauseMigrationForRateLimit(ctx, payload.MigrationID, resumeAfter)
		if err == nil && !paused && retry {
			mig, loadErr := p.migrations.GetMigration(payload.MigrationID)
			if loadErr != nil {
				return loadErr
			}
			paused = mig.Status == "WAITING_RATE_LIMIT"
		}
		return err
	})
	if err != nil {
		processorLogf("[Worker %s] Failed to pause migration %s for provider rate limit: %v", p.workerID, payload.MigrationID, err)
		return
	}
	if !paused {
		processorLogf("[Worker %s] Did not pause migration %s for provider rate limit because its status changed", p.workerID, payload.MigrationID)
		return
	}
	processorLogf("[Worker %s] Provider limit reached for migration %s; waiting until %s\n", p.workerID, payload.MigrationID, resumeAfter.UTC().Format(time.RFC3339))
	p.failures.jobStopped(payload.MigrationID, task.ID)
	task.Status = "PENDING"
	if err := p.recordMigrationTask(ctx, outcome, task); err != nil {
		processorLogf("[Worker %s] Failed to requeue task %s after rate-limit pause: %v", p.workerID, task.ID, err)
	}
}

// failMigrationForAuthentication fails the migration together with its task and
// all open tasks in one transaction.
func (p *Processor) failMigrationForAuthentication(ctx context.Context, outcome *outcomeRecorder, payload *queue.Payload, task *db.Task) {
	p.failMigrationForFatalError(ctx, outcome, payload, task, "")
}

// failMigrationForFatalError stops the migration immediately and cancels all
// open tasks. When errorCode is non-empty (e.g. IMAP_MAILBOX_FULL or
// IMAP_AUTH_FAILED), that typed code is stored as the migration error.
func (p *Processor) failMigrationForFatalError(ctx context.Context, outcome *outcomeRecorder, payload *queue.Payload, task *db.Task, errorCode string) {
	errMsg := "Authentication failed — please check your credentials and start a new migration"
	reason := "auth_error"
	if errorCode != "" {
		errMsg = errorCode
		reason = errorCode
	}
	processorLogf("[Worker %s] Fatal job error (%s) detected for task %s (migration %s) — stopping migration immediately\n", p.workerID, reason, task.ID, payload.MigrationID)
	var finalized bool
	err := outcome.record(ctx, func(ctx context.Context) (err error) {
		finalized, err = p.migrations.FailMigrationForAuthentication(ctx, task, errMsg)
		return err
	})
	p.failures.jobStopped(payload.MigrationID, task.ID)
	if err != nil {
		processorLogf("[Worker %s] atomically finalizing fatal error for migration %s: %v\n", p.workerID, payload.MigrationID, err)
		return
	}
	if !finalized {
		return
	}
	if owner, oerr := p.migrations.GetMigrationOwnerID(payload.MigrationID); oerr == nil {
		details, _ := json.Marshal(map[string]string{"phase": "transfer", "reason": reason})
		p.audit(db.AuditEntry{UserID: sql.NullString{String: owner, Valid: true}, Action: db.AuditMigrationFailed, Target: payload.MigrationID, Details: details})
	}
}

// completeMigrationTask owns the durable success outcome after transfer and
// integrity work have succeeded. Keeping it alongside failure handling makes
// all terminal task state transitions local to one lifecycle stage.
func (p *Processor) completeMigrationTask(ctx context.Context, migration *db.Migration, task *db.Task) error {
	if err := p.finishMigrationTask(ctx, migration, task, task.FileSize); err != nil {
		return err
	}
	_ = p.migrations.ResetLiveBytes(ctx, migration.ID)
	p.reconcileFileManagerTransferIfDone(migration)
	return nil
}

func (p *Processor) completeMigrationDirectoryTask(ctx context.Context, migration *db.Migration, task *db.Task) error {
	if err := p.finishMigrationTask(ctx, migration, task, 0); err != nil {
		return err
	}
	p.reconcileFileManagerTransferIfDone(migration)
	return nil
}

// finishMigrationTask persists COMPLETED with the given transferred bytes and
// clears connection-loss tracking. Files and directories differ only in bytes.
func (p *Processor) finishMigrationTask(ctx context.Context, migration *db.Migration, task *db.Task, bytes int64) error {
	task.Status = "COMPLETED"
	task.ErrorMessage = sql.NullString{}
	if fileManagerTransferOperation(migration.PickerSessionID) != "" {
		task.ChecksumVerified = true
	}
	if err := p.migrations.UpdateMigrationTaskAndProgress(ctx, task, 1, bytes, 0, 0, 0); err != nil {
		return markDatabaseError(err)
	}
	p.failures.taskSucceeded(migration.ID, task.ID)
	return nil
}

func (p *Processor) skipMigrationTask(ctx context.Context, task *db.Task, reason string) error {
	return p.skipMigrationTaskWithBytes(ctx, task, reason, task.FileSize, 1, task.FileSize)
}

func (p *Processor) skipMigrationDirectoryTask(ctx context.Context, task *db.Task, reason string) error {
	return p.skipMigrationTaskWithBytes(ctx, task, reason, 0, 0, 0)
}

func (p *Processor) skipMigrationTaskWithBytes(ctx context.Context, task *db.Task, reason string, bytes int64, skipped int, skippedBytes int64) error {
	task.Status = "SKIPPED"
	task.ErrorMessage = sql.NullString{String: sanitize.SanitizeError(reason), Valid: true}
	if err := p.migrations.UpdateMigrationTaskAndProgress(ctx, task, 1, bytes, skipped, 0, skippedBytes); err != nil {
		return markDatabaseError(err)
	}
	p.failures.taskEnded(task.ID)
	return nil
}

// audit records an audit entry; it is a no-op for a processor built without a
// database (tests).
func (p *Processor) audit(e db.AuditEntry) {
	if p.auditLog == nil {
		return
	}
	p.auditLog.WriteAuditLog(e)
}
