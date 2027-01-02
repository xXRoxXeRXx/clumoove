package main

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"backend/internal/db"
	"backend/internal/indexer"
	"backend/internal/queue"
)

type workerMaintenance struct {
	migrations              db.MigrationStore
	syncs                   db.SyncStore
	tasks                   db.TaskStore
	backups                 db.BackupStore
	restores                db.RestoreStore
	notifications           db.NotificationStore
	queue                   *queue.Queue
	indexer                 *indexer.Indexer
	workerID                string
	secretKey               string
	recoveredIndexers       sync.WaitGroup
	recoveryAttempts        sync.Map
	recoveryCursorMu        sync.Mutex
	migrationRecoveryCursor string
	syncRecoveryCursor      string
}

func newWorkerMaintenance(database *sql.DB, q *queue.Queue, idx *indexer.Indexer, workerID, secretKey string) *workerMaintenance {
	var migrations db.MigrationStore
	var syncs db.SyncStore
	var tasks db.TaskStore
	var backups db.BackupStore
	var restores db.RestoreStore
	var notifications db.NotificationStore
	if database != nil {
		migrations = db.NewMigrationStore(database)
		syncs = db.NewSyncStore(database)
		tasks = db.NewTaskStore(database)
		backups = db.NewBackupStore(database)
		restores = db.NewRestoreStore(database)
		notifications = db.NewNotificationStore(database)
	}
	return &workerMaintenance{
		migrations:    migrations,
		syncs:         syncs,
		tasks:         tasks,
		backups:       backups,
		restores:      restores,
		notifications: notifications,
		queue:         q,
		indexer:       idx,
		workerID:      workerID,
		secretKey:     secretKey,
	}
}

func (m *workerMaintenance) notifyTaskAvailable(ctx context.Context) {
	if m.tasks == nil {
		return
	}
	if err := m.tasks.NotifyTaskAvailable(ctx); err != nil {
		workerLogf("maintenance", "[Queue] pg_notify task_available failed (non-fatal): %v\n", err)
	}
}

// RecoverStartupTasks requeues tasks this worker left behind before a restart.
func (m *workerMaintenance) RecoverStartupTasks(ctx context.Context) {
	if m.tasks == nil {
		return
	}
	rowsAffected, err := m.tasks.RecoverAbandonedTasks(ctx, m.workerID)
	if err != nil {
		workerLogf("maintenance", "[Worker %s] Error recovering abandoned tasks: %v\n", m.workerID, err)
		return
	}
	if rowsAffected > 0 {
		workerLogf("maintenance", "[Worker %s] Recovered %d abandoned tasks\n", m.workerID, rowsAffected)
	}
}

// Loops returns the background maintenance schedulers owned by the worker runtime.
func (m *workerMaintenance) Loops() []backgroundLoop {
	loop := func(name string, run func(ctx context.Context)) backgroundLoop {
		return backgroundLoop{Name: name, Run: func(ctx context.Context) error {
			run(ctx)
			return nil
		}}
	}
	return []backgroundLoop{
		loop("worker_liveness", m.runWorkerLiveness),
		loop("abandoned_worker_cleanup", m.runAbandonedWorkerCleanup),
		loop("retry_scheduler", m.runRetryScheduler),
		loop("rate_limit_recovery", m.awaitRecoveredIndexers(m.runRateLimitRecoveryScheduler)),
		loop("connection_recovery", m.awaitRecoveredIndexers(m.runConnectionRecoveryScheduler)),
		loop("orphaned_task_recovery", m.runOrphanedRunningTasksRecovery),
		loop("progress_reconciler", m.runProgressReconciler),
	}
}

func (m *workerMaintenance) runWorkerLiveness(ctx context.Context) {
	m.refreshWorkerLease(ctx)

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.refreshWorkerLease(ctx)
		}
	}
}

func (m *workerMaintenance) refreshWorkerLease(ctx context.Context) {
	opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := m.queue.RegisterActiveWorker(opCtx, m.workerID, 120*time.Second); err != nil {
		workerLogf("maintenance", "[Liveness] Error registering active worker: %v\n", err)
	}
}

func (m *workerMaintenance) runAbandonedWorkerCleanup(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			passCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			m.cleanupAbandonedWorkers(passCtx)
			cancel()
		}
	}
}

func (m *workerMaintenance) cleanupAbandonedWorkers(ctx context.Context) {
	deadWorkers, err := m.queue.GetAbandonedWorkerQueues(ctx, m.tasks)
	if err != nil {
		workerLogf("maintenance", "[Liveness] Error scanning for dead workers: %v\n", err)
		return
	}
	for _, deadWorkerID := range deadWorkers {
		if ctx.Err() != nil {
			return
		}
		if deadWorkerID == m.workerID {
			continue
		}
		claimed, err := m.queue.TryClaimWorkerRecoveryLock(ctx, deadWorkerID, 120*time.Second)
		if err != nil || !claimed {
			continue
		}
		if rowsAffected, err := m.tasks.RecoverAbandonedTasks(ctx, deadWorkerID); err != nil {
			workerLogf("maintenance", "[Liveness] Error recovering tasks for worker %s: %v\n", deadWorkerID, err)
		} else {
			if rowsAffected > 0 {
				workerLogf("maintenance", "[Liveness] Recovered %d abandoned tasks for worker %s\n", rowsAffected, deadWorkerID)
			}
			m.notifyTaskAvailable(ctx)
		}
	}
}

func (m *workerMaintenance) runRetryScheduler(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.requeueFailedTasks(ctx)
		}
	}
}

func (m *workerMaintenance) requeueFailedTasks(ctx context.Context) {
	requeued, err := m.tasks.RequeueDueFailedTasks(ctx, time.Now())
	if err != nil {
		workerLogf("maintenance", "[RetryScheduler] re-enqueue tasks: %v\n", err)
		return
	}
	if requeued > 0 {
		workerLogf("maintenance", "[RetryScheduler] Re-enqueued %d task(s)\n", requeued)
		m.notifyTaskAvailable(ctx)
	}
}

func (m *workerMaintenance) runRateLimitRecoveryScheduler(ctx context.Context) {
	// Check immediately on startup so jobs whose resume_after passed
	// during a worker restart resume without waiting for the first tick.
	m.resumeRateLimitedJobs(ctx)

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.resumeRateLimitedJobs(ctx)
		}
	}
}

func (m *workerMaintenance) resumeRateLimitedJobs(ctx context.Context) {
	now := time.Now()
	if m.migrations != nil {
		resumed, err := m.migrations.ResumeDueRateLimitedMigrations(ctx, now)
		if err != nil {
			workerLogf("maintenance", "[RateLimitRecovery] resume due migrations: %v\n", err)
		}
		notify := false
		for _, r := range resumed {
			workerLogf("maintenance", "[RateLimitRecovery] Provider limit window elapsed for migration %s; resuming\n", r.ID)
			if r.NeedsDiscovery && m.indexer != nil {
				m.recoveredIndexers.Add(1)
				id := r.ID
				go func() {
					defer m.recoveredIndexers.Done()
					m.indexer.Start(ctx, id)
				}()
			} else {
				notify = true
			}
		}
		if notify {
			m.notifyTaskAvailable(ctx)
		}
	}
	if m.backups != nil {
		resumed, err := m.backups.ResumeDueRateLimitedBackupRunsContext(ctx, now)
		if err != nil {
			workerLogf("maintenance", "[RateLimitRecovery] resume due backup runs: %v\n", err)
		} else if resumed > 0 {
			workerLogf("maintenance", "[RateLimitRecovery] Re-queued %d rate-limited backup run(s)\n", resumed)
		}
	}
	if m.restores != nil {
		resumed, err := m.restores.ResumeDueRateLimitedRestoreRunsContext(ctx, now)
		if err != nil {
			workerLogf("maintenance", "[RateLimitRecovery] resume due restore runs: %v\n", err)
		} else if resumed > 0 {
			workerLogf("maintenance", "[RateLimitRecovery] Resumed %d rate-limited restore run(s)\n", resumed)
		}
	}
}

func (m *workerMaintenance) runProgressReconciler(ctx context.Context) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	repairTicker := time.NewTicker(5 * time.Minute)
	defer repairTicker.Stop()
	m.repairMissingMigrationNotifications()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.reconcileActiveMigrations(ctx)
			m.reconcileActiveSyncJobs(ctx)
		case <-repairTicker.C:
			m.repairMissingMigrationNotifications()
		}
	}
}

func (m *workerMaintenance) repairMissingMigrationNotifications() {
	if _, err := m.notifications.RepairMissingMigrationNotificationEvents(100); err != nil {
		workerLogf("maintenance", "[NotificationRepair] migration outbox repair: %v\n", err)
	}
}

func (m *workerMaintenance) reconcileActiveMigrations(ctx context.Context) {
	// A read failure still returns the ids read before it; reconciling them is
	// idempotent, so the failure is logged and the sweep carries on.
	ids, err := m.migrations.ListRunningMigrationIDs(ctx)
	if err != nil {
		workerLogf("maintenance", "[ProgressReconciler] DB query error: %v\n", err)
	}

	for _, id := range ids {
		requeued, err := m.migrations.MaybeRetryFailedMigrationTasks(ctx, id)
		if err != nil {
			workerLogf("maintenance", "[ProgressReconciler] error checking failed tasks retry for migration %s: %v\n", id, err)
		}
		if requeued {
			m.notifyTaskAvailable(ctx)
		}
		if err := m.migrations.ReconcileMigrationProgress(id); err != nil {
			workerLogf("maintenance", "[ProgressReconciler] error reconciling migration %s: %v\n", id, err)
		}
	}
}

func (m *workerMaintenance) reconcileActiveSyncJobs(ctx context.Context) {
	passes, err := m.syncs.ListRunningSyncPasses(ctx)
	if err != nil {
		workerLogf("maintenance", "[ProgressReconciler] Sync DB query error: %v\n", err)
	}

	for _, pass := range passes {
		if err := m.syncs.ReconcileSyncJobProgress(pass.ID, pass.Generation); err != nil {
			workerLogf("maintenance", "[ProgressReconciler] error reconciling sync job %s: %v\n", pass.ID, err)
		}
	}
}

func (m *workerMaintenance) runOrphanedRunningTasksRecovery(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(5 * time.Minute):
	}

	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.requeueOrphanedRunningTasks(ctx)
		}
	}
}

func (m *workerMaintenance) requeueOrphanedRunningTasks(ctx context.Context) {
	count, err := m.tasks.RequeueOrphanedRunningTasks(ctx)
	if err != nil {
		workerLogf("maintenance", "[OrphanedTaskRecovery] DB update error: %v\n", err)
		return
	}
	if count > 0 {
		workerLogf("maintenance", "[OrphanedTaskRecovery] Re-enqueued %d orphaned RUNNING tasks\n", count)
		m.notifyTaskAvailable(ctx)
	}
}
