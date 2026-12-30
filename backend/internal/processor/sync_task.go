package processor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"backend/internal/claim"
	"backend/internal/db"
	"backend/internal/providerconn"
	"backend/internal/queue"
	"backend/internal/sanitize"
	"backend/internal/storage"
	"backend/internal/targetpath"
	"backend/internal/throttle"
	"backend/internal/transfer"
)

type syncDirCreator interface {
	sanitize.DirectoryLister
	CreateDirectory(ctx context.Context, resourceType, path string) error
}

type syncTransferTarget interface {
	CreateParentDirectories(ctx context.Context, resourceType, path string) error
	transfer.Promoter
	transfer.Target
	storage.FileHasher
	atomicRenameChecker
	VerificationMode() storage.VerificationMode
}

// syncTargetPath returns the path of a sync task on the target provider. The
// sync engine chooses it, including the names that the target requires.
func syncTargetPath(task *db.Task, targetDir string) string {
	if task.ResolvedTargetPath != "" {
		return task.ResolvedTargetPath
	}
	return path.Clean(path.Join(targetDir, task.FilePath))
}

// syncTargetRequest describes where a sync task writes. onSource is true when a
// two-way sync writes back to the source. The sync engine has already chosen the
// name on that side, so the path must be used exactly as it is.
func syncTargetRequest(task *db.Task, job *db.SyncJob, onSource bool) targetpath.Request {
	if onSource {
		return targetpath.Request{
			SourcePath:     task.FilePath,
			TargetProvider: job.SourceProvider,
			ResourceType:   task.ResourceType,
			PersistedPath:  task.FilePath,
		}
	}
	return targetpath.Request{
		SourcePath:     task.FilePath,
		TargetDir:      job.TargetDir,
		TargetProvider: job.TargetProvider,
		ResourceType:   task.ResourceType,
		PersistedPath:  task.ResolvedTargetPath,
	}
}

// processSyncTask handles execution of a single task belonging to a sync job.
func (p *Processor) processSyncTask(ctx context.Context, payload *queue.Payload, threadID int, pool *providerPool) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	p.activeTasks.Store(payload.TaskID, activeTaskInfo{
		syncJobID:      payload.SyncJobID,
		syncGeneration: payload.PassGeneration,
		cancel:         cancel,
	})
	defer func() {
		p.activeTasks.Delete(payload.TaskID)
	}()

	// 1. Fetch Sync Job
	job, err := p.syncs.GetSyncJob(payload.SyncJobID)
	if err != nil {
		return fmt.Errorf("failed to fetch sync job: %w", markDatabaseError(err))
	}
	ctx = storage.WithLocalUserScope(ctx, job.UserID)
	task, err := p.tasks.GetTask(ctx, payload.TaskID)
	if err != nil {
		return fmt.Errorf("failed to fetch task: %w", markDatabaseError(err))
	}
	task.ClaimEpoch = payload.ClaimEpoch
	if task.SyncJobID != payload.SyncJobID || task.PassGeneration != job.RunGeneration {
		return nil
	}

	// A paused worker must acknowledge cancellation durably; do not return it to
	// PENDING where a resumed pass could claim it.
	if job.Status == "PAUSED_CONNECTION_LOSS" || job.Status == "PAUSED" {
		task.Status = "CANCELLED"
		_ = p.syncs.UpdateClaimedSyncTaskStatus(ctx, task)
		return nil
	}

	if job.Status == "COMPLETED" || job.Status == "FAILED" {
		task.Status = "SKIPPED"
		_ = p.syncs.UpdateClaimedSyncTaskStatus(ctx, task)
		return nil
	}

	// Parse action/metadata
	var meta map[string]interface{}
	if err := json.Unmarshal(task.Metadata, &meta); err != nil {
		processorLogf("[Worker] Failed to parse task metadata for task %s: %v", task.ID, err)
		return fmt.Errorf("failed to parse task metadata: %w", err)
	}
	action, _ := meta["action"].(string)
	side, _ := meta["side"].(string)

	processorLogf("[Worker %s] Thread %d -> Request: [%s] %s (%d bytes) [%s -> %s]\n",
		p.workerID, threadID, strings.ToUpper(action), task.FilePath, task.FileSize, job.SourceProvider, job.TargetProvider)

	if _, err := p.tokenRefresher().EnsureFreshSyncToken(ctx, job, "source", ""); err != nil {
		return fmt.Errorf("failed to refresh source OAuth token: %w", err)
	}
	if _, err := p.tokenRefresher().EnsureFreshSyncToken(ctx, job, "target", ""); err != nil {
		return fmt.Errorf("failed to refresh target OAuth token: %w", err)
	}

	conn := providerconn.New(p.secretKey, nil)
	poolKey := syncProviderPoolKey(job.ID, task.PassGeneration)
	sourceSpec := providerPoolSpec{
		providerType: job.SourceProvider, url: job.SourceURL, username: job.SourceUsername,
		passwordEncrypted:      job.SourcePasswordEncrypted,
		megaSessionIDEncrypted: job.SourceMegaSessionIDEncrypted, megaMasterKeyEncrypted: job.SourceMegaMasterKeyEncrypted,
		threads:   job.Threads,
		connector: conn,
	}
	targetSpec := providerPoolSpec{
		providerType: job.TargetProvider, url: job.TargetURL, username: job.TargetUsername,
		passwordEncrypted:      job.TargetPasswordEncrypted,
		megaSessionIDEncrypted: job.TargetMegaSessionIDEncrypted, megaMasterKeyEncrypted: job.TargetMegaMasterKeyEncrypted,
		threads:   job.Threads,
		connector: conn,
	}

	// Handle directory creation tasks (action == "mkdir").
	// Enqueued by the sync engine for directories present on one side but
	// missing on the other. We create the directory on the appropriate client
	// and skip the full file-transfer pipeline.
	if action == "mkdir" {
		// Determine which client and path to create the directory on.
		// side == "source" means create on source (two-way: target has the dir, source doesn't).
		// side == "" or "target" means create on target (one-way or two-way source->target).
		var mkClient syncDirCreator
		if side == "source" {
			unlockMegaTarget := p.lockMegaTarget(job.SourceProvider, job.SourceURL, job.SourceUsername)
			defer unlockMegaTarget()
			mkClient, err = acquirePoolRole[syncDirCreator](pool, ctx, poolKey, "source", sourceSpec)
			if err != nil {
				return fmt.Errorf("failed to connect to source provider for mkdir: %w", err)
			}
		} else {
			unlockMegaTarget := p.lockMegaTarget(job.TargetProvider, job.TargetURL, job.TargetUsername)
			defer unlockMegaTarget()
			mkClient, err = acquirePoolRole[syncDirCreator](pool, ctx, poolKey, "target", targetSpec)
			if err != nil {
				return fmt.Errorf("failed to connect to target provider for mkdir: %w", err)
			}
		}

		mkReq := syncTargetRequest(task, job, side == "source")
		mkReq.IsDir = true
		mkReq.Lister = mkClient
		res, err := targetpath.Resolve(ctx, mkReq)
		if err != nil {
			return fmt.Errorf("failed to resolve directory target path: %w", err)
		}
		if res.Skipped() {
			if res.SkipKind == targetpath.SkipCaseCollision {
				processorLogf("[Worker] Directory case collision detected: %s (%s)", res.TargetPath, res.SkipReason)
			}
			task.Status = "SKIPPED"
			task.ErrorMessage = sql.NullString{String: res.SkipReason, Valid: true}
			return p.finishSyncTask(ctx, task, 1, 0, 0)
		}
		mkPath := res.TargetPath

		if err := mkClient.CreateDirectory(ctx, task.ResourceType, mkPath); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", mkPath, err)
		}
		task.Status = "COMPLETED"
		task.ChecksumVerified = true
		return p.finishSyncTask(ctx, task, 1, 0, 0)
	}

	// Setup clients depending on action
	if action == "delete" {
		var delClient fileDeleter
		var delPath string
		if side == "source" {
			delClient, err = acquirePoolRole[fileDeleter](pool, ctx, poolKey, "source", sourceSpec)
			if err != nil {
				return fmt.Errorf("failed to connect to source provider: %w", err)
			}
			delPath = task.FilePath
		} else {
			delClient, err = acquirePoolRole[fileDeleter](pool, ctx, poolKey, "target", targetSpec)
			if err != nil {
				return fmt.Errorf("failed to connect to target provider: %w", err)
			}
			delPath = syncTargetPath(task, job.TargetDir)
		}
		if err := delClient.DeleteFile(ctx, task.ResourceType, delPath); err != nil {
			if side == "source" {
				return fmt.Errorf("failed to delete source file: %w", err)
			}
			return fmt.Errorf("failed to delete target file: %w", err)
		}

		// Success
		task.Status = "COMPLETED"
		task.ChecksumVerified = true
		return p.finishSyncTask(ctx, task, 0, 1, 0)
	}

	if action == "conflict_copy" {
		var renClient fileRenamer
		renClient, err = acquirePoolRole[fileRenamer](pool, ctx, poolKey, "target", targetSpec)
		if err != nil {
			return fmt.Errorf("failed to connect to target provider for conflict: %w", err)
		}

		tgtPath := syncTargetPath(task, job.TargetDir)
		dir := path.Dir(tgtPath)
		base := path.Base(tgtPath)
		ext := path.Ext(base)
		nameWithoutExt := strings.TrimSuffix(base, ext)
		ts := time.Now().Format("20060102150405")
		conflictName := fmt.Sprintf("%s.conflict-%s%s", nameWithoutExt, ts, ext)
		newPath := path.Clean(path.Join(dir, conflictName))

		err = renClient.RenameFile(ctx, task.ResourceType, tgtPath, newPath)
		if err != nil {
			return fmt.Errorf("failed to rename target to conflict copy: %w", err)
		}

		// Success
		task.Status = "COMPLETED"
		task.ChecksumVerified = true
		return p.finishSyncTask(ctx, task, 1, 0, 0)
	}

	// Handle upload and download
	var srcClient inspectingTransferSource
	var tgtClient syncTransferTarget
	var srcPath, tgtPath string
	var srcProvider, tgtProvider string

	if action == "download" {
		// Download: Target -> Source (Two-Way pull)
		srcClient, err = acquirePoolRole[inspectingTransferSource](pool, ctx, poolKey, "target", targetSpec)
		if err != nil {
			return fmt.Errorf("failed to connect to target (source) provider: %w", err)
		}

		srcPath = syncTargetPath(task, job.TargetDir)
		srcProvider = job.TargetProvider
		tgtProvider = job.SourceProvider
	} else {
		// Upload: Source -> Target (Standard migration style)
		srcClient, err = acquirePoolRole[inspectingTransferSource](pool, ctx, poolKey, "source", sourceSpec)
		if err != nil {
			return fmt.Errorf("failed to connect to source provider: %w", err)
		}

		srcPath = task.FilePath
		srcProvider = job.SourceProvider
		tgtProvider = job.TargetProvider
	}
	targetURL, targetUsername := job.TargetURL, job.TargetUsername
	if tgtProvider == job.SourceProvider {
		targetURL, targetUsername = job.SourceURL, job.SourceUsername
	}
	unlockMegaTarget := p.lockMegaTarget(tgtProvider, targetURL, targetUsername)
	defer unlockMegaTarget()
	if action == "download" {
		tgtClient, err = acquirePoolRole[syncTransferTarget](pool, ctx, poolKey, "source", sourceSpec)
		if err != nil {
			return fmt.Errorf("failed to connect to source (target) provider: %w", err)
		}
	} else {
		tgtClient, err = acquirePoolRole[syncTransferTarget](pool, ctx, poolKey, "target", targetSpec)
		if err != nil {
			return fmt.Errorf("failed to connect to target provider: %w", err)
		}
	}
	req := syncTargetRequest(task, job, action == "download")
	req.ConflictStrategy = "OVERWRITE"
	req.Target = tgtClient
	res, err := targetpath.Resolve(ctx, req)
	if err != nil {
		return fmt.Errorf("failed to resolve sync target path: %w", err)
	}
	if res.Skipped() {
		task.Status = "SKIPPED"
		task.ErrorMessage = sql.NullString{String: res.SkipReason, Valid: true}
		return p.finishSyncTask(ctx, task, 0, 0, 0)
	}
	tgtPath = res.TargetPath

	// Create directories if needed
	if err := tgtClient.CreateParentDirectories(ctx, task.ResourceType, tgtPath); err != nil {
		return fmt.Errorf("failed to create target directories: %w", err)
	}

	// The stored limit initializes the throttler for a new pass. Set it again
	// for a reused throttler because mid-pass changes arrive via Pub/Sub, while
	// the map keeps the throttler for subsequent passes.
	throttler, _ := p.throttlers.LoadOrStore(job.ID, throttle.NewMigrationThrottler(job.BandwidthLimitMbps))
	jobThrottler := throttler.(*throttle.MigrationThrottler)
	jobThrottler.SetLimit(job.BandwidthLimitMbps)

	progressChan := make(chan int64, 10)
	progressDone := make(chan struct{})
	held := p.holdTaskClaim(ctx, task.ID, func(ctx context.Context) (bool, error) {
		return p.tasks.HeartbeatSyncTaskClaim(ctx, task.Lease(), task.PassGeneration)
	})
	defer func() { err = held.Explain(err) }()
	ctx = held.Context()

	go func() {
		defer close(progressDone)
		var bufferedBytes int64
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case bytes, ok := <-progressChan:
				if !ok {
					if bufferedBytes > 0 {
						_ = p.syncs.AddSyncJobLiveBytesForGeneration(ctx, job.ID, task.PassGeneration, bufferedBytes)
						bufferedBytes = 0
					}
					return
				}
				bufferedBytes += bytes
				held.bytesMoved()
			case <-ticker.C:
				if bufferedBytes > 0 {
					_ = p.syncs.AddSyncJobLiveBytesForGeneration(ctx, job.ID, task.PassGeneration, bufferedBytes)
					bufferedBytes = 0
				}
			}
		}
	}()

	defer func() {
		close(progressChan)
		<-progressDone
		held.Release()
	}()

	if err := executeSyncTransfer(ctx, syncTransfer{
		Task:           task,
		Source:         srcClient,
		Target:         tgtClient,
		SourceProvider: srcProvider,
		TargetProvider: tgtProvider,
		SourcePath:     srcPath,
		TargetPath:     tgtPath,
		Throttler:      jobThrottler,
		Progress:       progressChan,
	}); err != nil {
		return err
	}
	if err := held.Settle(); err != nil {
		return err
	}
	task.Status = "COMPLETED"
	return p.finishSyncTask(ctx, task, 1, 0, task.FileSize)
}

// finishSyncTask persists a COMPLETED or SKIPPED task with its progress and
// clears its connection-loss tracking. Only a completed task proves that the
// connection works, so only that ends the loss streak of the whole job.
func (p *Processor) finishSyncTask(ctx context.Context, task *db.Task, changed, deleted int, bytes int64) error {
	if err := p.syncs.UpdateSyncTaskStatusAndIncrementProgress(ctx, task, 1, changed, deleted, 0, bytes); err != nil {
		return markDatabaseError(err)
	}
	if task.Status == "COMPLETED" {
		p.failures.taskSucceeded(task.SyncJobID, task.ID)
	} else {
		p.failures.taskEnded(task.ID)
	}
	return nil
}

// handleSyncTaskFailure applies the decision of taskFailures to a sync task and
// its pass. An outage of the database is waited out, see outcomeRecorder.
func (p *Processor) handleSyncTaskFailure(ctx context.Context, payload *queue.Payload, procErr error) {
	outcome := newOutcomeRecorder()
	task, ok := p.loadFailedTask(ctx, outcome, payload)
	if !ok {
		return
	}

	job, jobErr := p.syncs.GetSyncJob(payload.SyncJobID)
	if jobErr == nil && task.PassGeneration != job.RunGeneration {
		return
	}
	if jobErr == nil && (job.Status == "PAUSED" || job.Status == "PAUSED_CONNECTION_LOSS" || job.Status == "COMPLETED") {
		task.Status = "CANCELLED"
		if err := p.recordSyncTask(ctx, outcome, task); err != nil {
			processorLogf("Error cancelling sync task %s of a stopped job: %v", task.ID, err)
		}
		return
	}

	isShutdown := errors.Is(procErr, context.Canceled) || ctx.Err() != nil
	if isShutdown || errors.Is(procErr, claim.ErrLost) {
		// Without the claim this has no effect if another worker already has the task.
		p.requeueSyncTask(ctx, outcome, task)
		return
	}

	task.Attempts++
	task.ErrorMessage = sql.NullString{String: sanitize.SanitizeError(procErr.Error()), Valid: true}

	failure := taskFailure{JobID: payload.SyncJobID, TaskID: task.ID, Attempt: task.Attempts, Err: procErr}
	if jobErr == nil {
		failure.SourceProvider, failure.TargetProvider = job.SourceProvider, job.TargetProvider
	}
	decision := p.failures.decide(failure)
	if decision.DatabaseOutage {
		processorLogf("[Worker %s] Database outage interrupted task %s: %v", p.workerID, task.ID, procErr)
		task.Attempts--
		task.ErrorMessage = sql.NullString{String: databaseOutageMessage, Valid: true}
	}
	if decision.ConnectionLost {
		processorLogf("[Worker %s] Connection loss detected on sync task %s (job %s): %v\n", p.workerID, task.ID, payload.SyncJobID, procErr)
	}

	switch decision.Action {
	case actionRetryTask:
		p.retrySyncTask(ctx, outcome, task, decision.RetryAfter)
	case actionRefreshToken:
		if _, err := p.tokenRefresher().ForceRefreshSyncToken(ctx, job, decision.RefreshRole); err != nil {
			processorLogf("[Worker %s] OAuth 401 recovery refresh failed for sync task %s (job %s, %s): %v\n", p.workerID, task.ID, payload.SyncJobID, decision.RefreshRole, err)
			switch {
			case ctx.Err() != nil:
				task.Attempts--
				task.ErrorMessage = sql.NullString{}
				p.requeueSyncTask(ctx, outcome, task)
			case refreshFailedInDatabase(err):
				p.retrySyncTask(ctx, outcome, task, decision.RetryAfter)
			default:
				p.failSyncPassForAuthentication(ctx, outcome, payload, task)
			}
			return
		}
		processorLogf("[Worker %s] OAuth 401 for sync task %s (job %s, %s) — refreshed token\n", p.workerID, task.ID, payload.SyncJobID, decision.RefreshRole)
		task.ErrorMessage = sql.NullString{String: refreshedTokenMessage, Valid: true}
		p.retrySyncTask(ctx, outcome, task, decision.RetryAfter)
	case actionPauseJob:
		p.pauseSyncJobForConnectionLoss(ctx, outcome, payload, task)
	case actionFailJob:
		p.failSyncPassForAuthentication(ctx, outcome, payload, task)
	case actionFailTask:
		task.Status = "FAILED"
		task.NextRetryAt = sql.NullTime{}
		if err := p.recordFailedSyncTask(ctx, outcome, task); err != nil {
			processorLogf("Error recording terminal sync task failure for %s: %v", task.ID, err)
		}
	}
}

func (p *Processor) recordSyncTask(ctx context.Context, outcome *outcomeRecorder, task *db.Task) error {
	return outcome.record(ctx, func(ctx context.Context) error {
		return p.syncs.UpdateClaimedSyncTaskStatus(ctx, task)
	})
}

// recordFailedSyncTask records a task that failed for good, with its counter.
func (p *Processor) recordFailedSyncTask(ctx context.Context, outcome *outcomeRecorder, task *db.Task) error {
	return outcome.record(ctx, func(ctx context.Context) error {
		return p.syncs.UpdateSyncTaskStatusAndIncrementProgress(ctx, task, 1, 0, 0, 1, 0)
	})
}

func (p *Processor) recordSyncJobStatus(ctx context.Context, outcome *outcomeRecorder, task *db.Task, status string, errMsg *string) error {
	return outcome.recordForJob(ctx, func(ctx context.Context) (bool, error) {
		return p.tasks.HeartbeatSyncTaskClaim(ctx, task.Lease(), task.PassGeneration)
	}, func(ctx context.Context, _ bool) error {
		return p.syncs.UpdateSyncJobStatusForGeneration(ctx, task.SyncJobID, task.PassGeneration, status, errMsg)
	})
}

// requeueSyncTask releases an interrupted task without a failed attempt.
func (p *Processor) requeueSyncTask(ctx context.Context, outcome *outcomeRecorder, task *db.Task) {
	task.Status = "PENDING"
	if err := p.recordSyncTask(ctx, outcome, task); err != nil {
		processorLogf("Error returning interrupted sync task %s to pending: %v", task.ID, err)
	}
}

func (p *Processor) retrySyncTask(ctx context.Context, outcome *outcomeRecorder, task *db.Task, after time.Duration) {
	task.Status = "FAILED"
	task.NextRetryAt = sql.NullTime{Time: time.Now().Add(after), Valid: true}
	if err := p.recordSyncTask(ctx, outcome, task); err != nil {
		processorLogf("Error scheduling sync task %s retry: %v", task.ID, err)
	}
}

// pauseSyncJobForConnectionLoss requeues the task even if the job could not be
// paused. Unlike for a migration, both writes are fenced by the generation of
// the pass, so the task cannot leak into a later pass.
func (p *Processor) pauseSyncJobForConnectionLoss(ctx context.Context, outcome *outcomeRecorder, payload *queue.Payload, task *db.Task) {
	if err := p.recordSyncJobStatus(ctx, outcome, task, "PAUSED_CONNECTION_LOSS", nil); err != nil {
		processorLogf("[Worker %s] Failed to pause sync job %s after connection loss: %v", p.workerID, payload.SyncJobID, err)
	} else {
		p.failures.jobStopped(payload.SyncJobID, task.ID)
	}
	task.Status = "PENDING"
	if err := p.recordSyncTask(ctx, outcome, task); err != nil {
		processorLogf("Error re-queueing sync task %s after connection loss: %v", task.ID, err)
	}
}

// failSyncPassForAuthentication fails the pass and its task and cancels the
// tasks that have not started. Unlike for a migration, these are separate writes
// fenced by the generation, and there is no audit log entry.
func (p *Processor) failSyncPassForAuthentication(ctx context.Context, outcome *outcomeRecorder, payload *queue.Payload, task *db.Task) {
	authErrMsg := "Authentication failed - please check your credentials"
	if err := p.recordSyncJobStatus(ctx, outcome, task, "FAILED", &authErrMsg); err != nil {
		processorLogf("[Worker %s] Failed to stop sync job %s after an authentication error: %v", p.workerID, payload.SyncJobID, err)
	}
	p.failures.jobStopped(payload.SyncJobID, task.ID)

	task.Status = "FAILED"
	task.NextRetryAt = sql.NullTime{}
	if err := p.recordFailedSyncTask(ctx, outcome, task); err != nil {
		processorLogf("Error recording terminal sync task failure for %s: %v", task.ID, err)
		return
	}

	cancelled, err := p.syncs.CancelRemainingPendingSyncTasksForGeneration(task.SyncJobID, task.PassGeneration)
	if err != nil {
		processorLogf("Error cancelling pending sync tasks for job %s: %v", task.SyncJobID, err)
		return
	}
	if cancelled > 0 {
		if err := p.syncs.IncrementSyncJobProgressForGeneration(ctx, task.SyncJobID, task.PassGeneration, 0, 0, 0, cancelled, 0); err != nil {
			processorLogf("Error recording %d cancelled sync tasks for job %s: %v", cancelled, task.SyncJobID, err)
		}
	}
}
