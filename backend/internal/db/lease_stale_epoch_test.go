package db

import (
	"context"
	"database/sql"
	"testing"
)

const leaseTestMaintenanceID = "00000000-0000-0000-0000-0000000000a1"

func claimAndReclaimBackupVerifyTarget(t *testing.T, ctx context.Context, database *sql.DB, store BackupStore, remotePath string) (stale, current Lease, targetID string) {
	t.Helper()
	if err := database.QueryRow(`INSERT INTO backup_verify_targets (backup_maintenance_id, pack_remote_path, pack_sha256, pack_size_bytes) VALUES ($1, $2, decode(repeat('00', 32), 'hex'), 1) RETURNING id`, leaseTestMaintenanceID, remotePath).Scan(&targetID); err != nil {
		t.Fatal(err)
	}
	first, err := store.ClaimNextBackupVerifyTargetContext(ctx, leaseTestMaintenanceID, "worker-1")
	if err != nil || first == nil {
		t.Fatalf("first claim = (%v, %v)", first, err)
	}
	// The first worker's claim expires; the next claim recovers the target and
	// grants it to another worker under a higher epoch.
	if _, err := database.Exec(`UPDATE backup_verify_targets SET claim_deadline = CURRENT_TIMESTAMP - INTERVAL '1 minute' WHERE id = $1`, targetID); err != nil {
		t.Fatal(err)
	}
	second, err := store.ClaimNextBackupVerifyTargetContext(ctx, leaseTestMaintenanceID, "worker-2")
	if err != nil || second == nil {
		t.Fatalf("second claim = (%v, %v)", second, err)
	}
	if second.ID != first.ID {
		t.Fatalf("reclaimed target ID = %q, want %q", second.ID, first.ID)
	}
	if second.ClaimEpoch <= first.ClaimEpoch {
		t.Fatalf("epoch after reclaim = %d, want more than %d", second.ClaimEpoch, first.ClaimEpoch)
	}
	return first.Lease(), second.Lease(), targetID
}

func setupRestoreRunForLeaseTest(t *testing.T, database *sql.DB) string {
	t.Helper()
	var jobID, runID string
	if err := database.QueryRow(`INSERT INTO fixture.restore_jobs DEFAULT VALUES RETURNING id`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(`INSERT INTO fixture.restore_runs (restore_job_id, generation, status) VALUES ($1, 1, 'RUNNING') RETURNING id`, jobID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	return runID
}

func claimAndReclaimRestoreItem(t *testing.T, ctx context.Context, database *sql.DB, store RestoreStore, runID, snapshotPath string, isDir bool) (stale, current Lease, itemID string) {
	t.Helper()
	if err := database.QueryRow(`INSERT INTO fixture.restore_items (restore_run_id, snapshot_relative_path, is_dir, source_metadata, target_path) VALUES ($1, $2, $3, '{}'::jsonb, '/target') RETURNING id`, runID, snapshotPath, isDir).Scan(&itemID); err != nil {
		t.Fatal(err)
	}
	first, err := store.ClaimNextRestoreItemForWorkerContext(ctx, "worker-1")
	if err != nil || first == nil {
		t.Fatalf("first claim = (%v, %v)", first, err)
	}
	if first.ID != itemID {
		t.Fatalf("first claimed item = %q, want %q", first.ID, itemID)
	}
	// Stale recovery returns the item to PENDING; another worker claims it.
	if _, err := database.Exec(`UPDATE restore_items SET status = 'PENDING', worker_hash = NULL, claim_deadline = NULL WHERE id = $1`, itemID); err != nil {
		t.Fatal(err)
	}
	second, err := store.ClaimNextRestoreItemForWorkerContext(ctx, "worker-2")
	if err != nil || second == nil {
		t.Fatalf("second claim = (%v, %v)", second, err)
	}
	if second.ID != first.ID {
		t.Fatalf("reclaimed item ID = %q, want %q", second.ID, first.ID)
	}
	if second.ClaimEpoch <= first.ClaimEpoch {
		t.Fatalf("epoch after reclaim = %d, want more than %d", second.ClaimEpoch, first.ClaimEpoch)
	}
	return first.Lease(), second.Lease(), itemID
}

func TestBackupVerifyTargetRejectsWritesFromAStaleLeaseAfterReclaim(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	store := NewBackupStore(database)
	ctx := context.Background()

	if _, err := database.Exec(`WITH job AS (INSERT INTO fixture.backup_jobs DEFAULT VALUES RETURNING id)
		INSERT INTO backup_maintenance (id, backup_job_id, kind, verify_mode) SELECT $1, id, 'VERIFY', 'FULL' FROM job`, leaseTestMaintenanceID); err != nil {
		t.Fatal(err)
	}
	stale, current, targetID := claimAndReclaimBackupVerifyTarget(t, ctx, database, store, "packs/a")

	if _, err := store.CompleteBackupVerifyTargetContext(ctx, stale, true, 1, 1); err != nil {
		t.Fatalf("stale complete: %v", err)
	}
	if err := store.MarkBackupVerifyTargetDamagedContext(ctx, stale); err != nil {
		t.Fatalf("stale mark damaged: %v", err)
	}
	if err := store.MarkBackupVerifyTargetReadContext(ctx, stale, 99); err != nil {
		t.Fatalf("stale mark read: %v", err)
	}
	if err := store.ReleaseBackupVerifyTargetClaimContext(ctx, stale); err != nil {
		t.Fatalf("stale release: %v", err)
	}

	var state, worker string
	var bytesRead int64
	var errorCode sql.NullString
	if err := database.QueryRow(`SELECT state, COALESCE(worker_hash, ''), bytes_read, error_code FROM backup_verify_targets WHERE id = $1`, targetID).Scan(&state, &worker, &bytesRead, &errorCode); err != nil {
		t.Fatal(err)
	}
	if state != "RUNNING" || worker != "worker-2" || bytesRead != 0 || errorCode.Valid {
		t.Fatalf("stale lease changed the re-claimed target: state=%s worker=%s bytes_read=%d error_code=%v", state, worker, bytesRead, errorCode)
	}

	if err := store.MarkBackupVerifyTargetReadContext(ctx, current, 42); err != nil {
		t.Fatalf("current lease mark read: %v", err)
	}
	if err := database.QueryRow(`SELECT bytes_read FROM backup_verify_targets WHERE id = $1`, targetID).Scan(&bytesRead); err != nil || bytesRead != 42 {
		t.Fatalf("bytes_read after current lease mark read = %d, %v", bytesRead, err)
	}
	if got, err := store.CompleteBackupVerifyTargetContext(ctx, current, true, 1, 1); err != nil || got != "COMPLETED" {
		t.Fatalf("current lease complete = (%q, %v), want COMPLETED", got, err)
	}
	if err := database.QueryRow(`SELECT state FROM backup_verify_targets WHERE id = $1`, targetID).Scan(&state); err != nil || state != "COMPLETED" {
		t.Fatalf("state after current lease complete = %q, %v", state, err)
	}

	_, damagedCurrent, damagedTargetID := claimAndReclaimBackupVerifyTarget(t, ctx, database, store, "packs/b")
	if err := store.MarkBackupVerifyTargetDamagedContext(ctx, damagedCurrent); err != nil {
		t.Fatalf("current lease mark damaged: %v", err)
	}
	if err := database.QueryRow(`SELECT state, error_code FROM backup_verify_targets WHERE id = $1`, damagedTargetID).Scan(&state, &errorCode); err != nil || state != "DAMAGED" || errorCode.String != "BACKUP_PACK_DAMAGED" {
		t.Fatalf("damaged target after current lease = (%q, %v, %v)", state, errorCode, err)
	}
}

func TestRestoreItemRejectsWritesFromAStaleLeaseAfterReclaim(t *testing.T) {
	t.Run("set target path, heartbeat, complete, and warn", func(t *testing.T) {
		database := newTestDatabaseWithUser(t)
		store := NewRestoreStore(database)
		ctx := context.Background()
		runID := setupRestoreRunForLeaseTest(t, database)
		stale, current, itemID := claimAndReclaimRestoreItem(t, ctx, database, store, runID, "a.txt", false)

		if err := store.SetRestoreItemTargetPathContext(ctx, stale, runID, "/stale"); err != nil {
			t.Fatalf("stale set target path: %v", err)
		}
		if state, err := store.HeartbeatRestoreItemContext(ctx, stale, runID, "worker-1"); err != nil || state != RestoreClaimLost {
			t.Fatalf("stale heartbeat = (%v, %v), want a lost claim", state, err)
		}
		if state, err := store.HeartbeatRestoreItemContext(ctx, current, runID, "worker-2"); err != nil || state != RestoreClaimHeld {
			t.Fatalf("current heartbeat = (%v, %v), want a held claim", state, err)
		}
		if completed, err := store.CompleteRestoreItemContext(ctx, stale, runID, 10, "HASH_VERIFIED"); err != nil || completed {
			t.Fatalf("stale complete = (%v, %v), want (false, nil)", completed, err)
		}

		var status, worker, targetPath string
		var resolved sql.NullString
		var processed int
		if err := database.QueryRow(`SELECT status, COALESCE(worker_hash, ''), target_path, resolved_target_path FROM restore_items WHERE id = $1`, itemID).Scan(&status, &worker, &targetPath, &resolved); err != nil {
			t.Fatal(err)
		}
		if status != "RUNNING" || worker != "worker-2" || targetPath != "/target" || resolved.Valid {
			t.Fatalf("stale lease changed the re-claimed item: status=%s worker=%s target=%s resolved=%v", status, worker, targetPath, resolved)
		}
		if err := database.QueryRow(`SELECT processed_files FROM restore_runs WHERE id = $1`, runID).Scan(&processed); err != nil || processed != 0 {
			t.Fatalf("run counters moved for a stale lease: processed_files=%d, %v", processed, err)
		}

		if err := store.SetRestoreItemTargetPathContext(ctx, current, runID, "/restored/a.txt"); err != nil {
			t.Fatalf("current set target path: %v", err)
		}
		if completed, err := store.CompleteRestoreItemContext(ctx, current, runID, 10, "HASH_VERIFIED"); err != nil || !completed {
			t.Fatalf("current complete = (%v, %v), want (true, nil)", completed, err)
		}
		if err := database.QueryRow(`SELECT status, target_path, resolved_target_path FROM restore_items WHERE id = $1`, itemID).Scan(&status, &targetPath, &resolved); err != nil || status != "COMPLETED" || targetPath != "/restored/a.txt" || resolved.String != "/restored/a.txt" {
			t.Fatalf("item after current complete = (%s, %s, %v, %v)", status, targetPath, resolved, err)
		}
		if err := database.QueryRow(`SELECT processed_files FROM restore_runs WHERE id = $1`, runID).Scan(&processed); err != nil || processed != 1 {
			t.Fatalf("processed_files after current complete = %d, %v", processed, err)
		}

		// Warn only applies to COMPLETED items, so test stale vs current after completion.
		if err := store.WarnRestoreItemContext(ctx, stale, runID, "RESTORE_METADATA_INVALID"); err != nil {
			t.Fatalf("stale warn: %v", err)
		}
		var errorCode sql.NullString
		if err := database.QueryRow(`SELECT status, error_code FROM restore_items WHERE id = $1`, itemID).Scan(&status, &errorCode); err != nil {
			t.Fatal(err)
		}
		if status != "COMPLETED" || errorCode.Valid {
			t.Fatalf("stale warn changed completed item: status=%s error_code=%v", status, errorCode)
		}
		if err := store.WarnRestoreItemContext(ctx, current, runID, "RESTORE_METADATA_INVALID"); err != nil {
			t.Fatalf("current warn: %v", err)
		}
		if err := database.QueryRow(`SELECT status, error_code FROM restore_items WHERE id = $1`, itemID).Scan(&status, &errorCode); err != nil || status != "WARNING" || errorCode.String != "RESTORE_METADATA_INVALID" {
			t.Fatalf("item after current warn = (%s, %v, %v)", status, errorCode, err)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		database := newTestDatabaseWithUser(t)
		store := NewRestoreStore(database)
		ctx := context.Background()
		runID := setupRestoreRunForLeaseTest(t, database)
		stale, current, itemID := claimAndReclaimRestoreItem(t, ctx, database, store, runID, "cancel.txt", false)
		if _, err := database.Exec(`UPDATE restore_runs SET status = 'CANCELLING' WHERE id = $1`, runID); err != nil {
			t.Fatal(err)
		}

		if state, err := store.HeartbeatRestoreItemContext(ctx, current, runID, "worker-2"); err != nil || state != RestoreClaimCancelling {
			t.Fatalf("heartbeat of a cancelled run = (%v, %v), want cancelling", state, err)
		}
		if err := store.CancelRestoreItemContext(ctx, stale, runID); err != nil {
			t.Fatalf("stale cancel: %v", err)
		}
		if n, err := store.FinalizeCancellingRestoreRunsContext(ctx); err != nil || n != 0 {
			t.Fatalf("finalize with a running item = (%d, %v), want 0", n, err)
		}
		if err := store.CancelRestoreItemContext(ctx, current, runID); err != nil {
			t.Fatalf("current cancel: %v", err)
		}
		// An item that was cancelled directly, as a suspension does, is not lost.
		if state, err := store.HeartbeatRestoreItemContext(ctx, current, runID, "worker-2"); err != nil || state != RestoreClaimCancelling {
			t.Fatalf("heartbeat of a cancelled item = (%v, %v), want cancelling", state, err)
		}
		if state, err := store.HeartbeatRestoreItemContext(ctx, stale, runID, "worker-1"); err != nil || state != RestoreClaimLost {
			t.Fatalf("stale heartbeat of a cancelled item = (%v, %v), want a lost claim", state, err)
		}
		if n, err := store.FinalizeCancellingRestoreRunsContext(ctx); err != nil || n != 1 {
			t.Fatalf("finalize after the item stopped = (%d, %v), want 1", n, err)
		}
		var itemStatus, runStatus string
		if err := database.QueryRow(`SELECT i.status, r.status FROM restore_items i JOIN restore_runs r ON r.id = i.restore_run_id WHERE i.id = $1`, itemID).Scan(&itemStatus, &runStatus); err != nil || itemStatus != "CANCELLED" || runStatus != "CANCELLED" {
			t.Fatalf("item and run = (%s, %s, %v), want both CANCELLED", itemStatus, runStatus, err)
		}
	})

	t.Run("retry", func(t *testing.T) {
		database := newTestDatabaseWithUser(t)
		store := NewRestoreStore(database)
		ctx := context.Background()
		runID := setupRestoreRunForLeaseTest(t, database)
		stale, current, itemID := claimAndReclaimRestoreItem(t, ctx, database, store, runID, "retry.txt", false)

		if retried, err := store.RetryRestoreItemContext(ctx, stale, runID, "RESTORE_TRANSFER_FAILED"); err != nil || retried {
			t.Fatalf("stale retry = (%v, %v), want (false, nil)", retried, err)
		}
		var status, worker string
		var attempts int
		var errorCode sql.NullString
		if err := database.QueryRow(`SELECT status, COALESCE(worker_hash, ''), attempts, error_code FROM restore_items WHERE id = $1`, itemID).Scan(&status, &worker, &attempts, &errorCode); err != nil {
			t.Fatal(err)
		}
		if status != "RUNNING" || worker != "worker-2" || attempts != 0 || errorCode.Valid {
			t.Fatalf("stale retry changed item: status=%s worker=%s attempts=%d error_code=%v", status, worker, attempts, errorCode)
		}

		if retried, err := store.RetryRestoreItemContext(ctx, current, runID, "RESTORE_TRANSFER_FAILED"); err != nil || !retried {
			t.Fatalf("current retry = (%v, %v), want (true, nil)", retried, err)
		}
		if err := database.QueryRow(`SELECT status, attempts, error_code FROM restore_items WHERE id = $1`, itemID).Scan(&status, &attempts, &errorCode); err != nil || status != "PENDING" || attempts != 1 || errorCode.String != "RESTORE_TRANSFER_FAILED" {
			t.Fatalf("item after current retry = (%s, %d, %v, %v)", status, attempts, errorCode, err)
		}
	})

	t.Run("fail", func(t *testing.T) {
		database := newTestDatabaseWithUser(t)
		store := NewRestoreStore(database)
		ctx := context.Background()
		runID := setupRestoreRunForLeaseTest(t, database)
		stale, current, itemID := claimAndReclaimRestoreItem(t, ctx, database, store, runID, "fail.txt", false)

		if err := store.FailRestoreItemContext(ctx, stale, runID, "RESTORE_TRANSFER_FAILED"); err != nil {
			t.Fatalf("stale fail: %v", err)
		}
		var status string
		var errorCode sql.NullString
		if err := database.QueryRow(`SELECT status, error_code FROM restore_items WHERE id = $1`, itemID).Scan(&status, &errorCode); err != nil {
			t.Fatal(err)
		}
		if status != "RUNNING" || errorCode.Valid {
			t.Fatalf("stale fail changed item: status=%s error_code=%v", status, errorCode)
		}

		if err := store.FailRestoreItemContext(ctx, current, runID, "RESTORE_TRANSFER_FAILED"); err != nil {
			t.Fatalf("current fail: %v", err)
		}
		if err := database.QueryRow(`SELECT status, error_code FROM restore_items WHERE id = $1`, itemID).Scan(&status, &errorCode); err != nil || status != "FAILED" || errorCode.String != "RESTORE_TRANSFER_FAILED" {
			t.Fatalf("item after current fail = (%s, %v, %v)", status, errorCode, err)
		}
	})

	t.Run("skip", func(t *testing.T) {
		database := newTestDatabaseWithUser(t)
		store := NewRestoreStore(database)
		ctx := context.Background()
		runID := setupRestoreRunForLeaseTest(t, database)
		stale, current, itemID := claimAndReclaimRestoreItem(t, ctx, database, store, runID, "skip.txt", false)

		if err := store.SkipRestoreItemContext(ctx, stale, runID, "RESTORE_TARGET_EXISTS"); err != nil {
			t.Fatalf("stale skip: %v", err)
		}
		var status string
		var errorCode sql.NullString
		if err := database.QueryRow(`SELECT status, error_code FROM restore_items WHERE id = $1`, itemID).Scan(&status, &errorCode); err != nil {
			t.Fatal(err)
		}
		if status != "RUNNING" || errorCode.Valid {
			t.Fatalf("stale skip changed item: status=%s error_code=%v", status, errorCode)
		}

		if err := store.SkipRestoreItemContext(ctx, current, runID, "RESTORE_TARGET_EXISTS"); err != nil {
			t.Fatalf("current skip: %v", err)
		}
		if err := database.QueryRow(`SELECT status, error_code FROM restore_items WHERE id = $1`, itemID).Scan(&status, &errorCode); err != nil || status != "SKIPPED" || errorCode.String != "RESTORE_TARGET_EXISTS" {
			t.Fatalf("item after current skip = (%s, %v, %v)", status, errorCode, err)
		}
	})

	t.Run("directory target path and complete", func(t *testing.T) {
		database := newTestDatabaseWithUser(t)
		store := NewRestoreStore(database)
		ctx := context.Background()
		runID := setupRestoreRunForLeaseTest(t, database)
		stale, current, dirID := claimAndReclaimRestoreItem(t, ctx, database, store, runID, "dir", true)

		var childID string
		if err := database.QueryRow(`INSERT INTO fixture.restore_items (restore_run_id, parent_item_id, snapshot_relative_path, is_dir, source_metadata, target_path) VALUES ($1, $2, 'dir/child.txt', FALSE, '{}'::jsonb, '/target') RETURNING id`, runID, dirID).Scan(&childID); err != nil {
			t.Fatal(err)
		}

		if err := store.SetRestoreDirectoryTargetPathContext(ctx, stale, runID, "dir", "/stale/dir"); err == nil {
			t.Fatal("stale set directory target path succeeded, want rejection error")
		}
		if err := store.CompleteRestoreDirectoryContext(ctx, stale, runID); err == nil {
			t.Fatal("stale complete directory succeeded, want rejection error")
		}

		var dirStatus, dirTarget, childTarget string
		if err := database.QueryRow(`SELECT status, target_path FROM restore_items WHERE id = $1`, dirID).Scan(&dirStatus, &dirTarget); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRow(`SELECT target_path FROM restore_items WHERE id = $1`, childID).Scan(&childTarget); err != nil {
			t.Fatal(err)
		}
		if dirStatus != "RUNNING" || dirTarget != "/target" || childTarget != "/target" {
			t.Fatalf("stale directory writes changed state: dirStatus=%s dirTarget=%s childTarget=%s", dirStatus, dirTarget, childTarget)
		}

		if err := store.SetRestoreDirectoryTargetPathContext(ctx, current, runID, "dir", "/restored/dir"); err != nil {
			t.Fatalf("current set directory target path: %v", err)
		}
		if err := store.CompleteRestoreDirectoryContext(ctx, current, runID); err != nil {
			t.Fatalf("current complete directory: %v", err)
		}
		if err := database.QueryRow(`SELECT status, target_path FROM restore_items WHERE id = $1`, dirID).Scan(&dirStatus, &dirTarget); err != nil || dirStatus != "COMPLETED" || dirTarget != "/restored/dir" {
			t.Fatalf("directory after current writes = (%s, %s, %v)", dirStatus, dirTarget, err)
		}
		if err := database.QueryRow(`SELECT target_path FROM restore_items WHERE id = $1`, childID).Scan(&childTarget); err != nil || childTarget != "/restored/dir/child.txt" {
			t.Fatalf("child target_path after current directory rename = (%s, %v)", childTarget, err)
		}
	})
}

func TestTaskRejectsWritesFromAStaleLeaseAfterReclaim(t *testing.T) {
	t.Run("migration task", func(t *testing.T) {
		database := newTestDatabaseWithUser(t)
		taskStore := NewTaskStore(database)
		migStore := NewMigrationStore(database)
		ctx := context.Background()

		var migID, taskID string
		if err := database.QueryRow(`INSERT INTO fixture.migrations (status) VALUES ('RUNNING') RETURNING id`).Scan(&migID); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRow(`INSERT INTO fixture.tasks (migration_id, status, claim_epoch) VALUES ($1, 'RUNNING', 2) RETURNING id`, migID).Scan(&taskID); err != nil {
			t.Fatal(err)
		}

		stale := &Task{ID: taskID, MigrationID: migID, ClaimEpoch: 1, Status: "COMPLETED"}
		current := &Task{ID: taskID, MigrationID: migID, ClaimEpoch: 2, Status: "COMPLETED"}

		if err := taskStore.UpdateClaimedTaskStatus(ctx, stale); err != sql.ErrNoRows {
			t.Fatalf("stale UpdateClaimedTaskStatus = %v, want sql.ErrNoRows", err)
		}
		if err := taskStore.TransitionClaimedTask(ctx, stale.Lease(), "PENDING"); err != sql.ErrNoRows {
			t.Fatalf("stale TransitionClaimedTask = %v, want sql.ErrNoRows", err)
		}
		if err := taskStore.UpdateClaimedTaskResolvedTargetPath(ctx, stale.Lease(), "/stale"); err != sql.ErrNoRows {
			t.Fatalf("stale UpdateClaimedTaskResolvedTargetPath = %v, want sql.ErrNoRows", err)
		}
		if ok, err := taskStore.ReserveClaimedTaskTargetPath(ctx, stale.Lease(), "/stale"); ok || err != sql.ErrNoRows {
			t.Fatalf("stale ReserveClaimedTaskTargetPath = (%v, %v), want (false, sql.ErrNoRows)", ok, err)
		}
		if err := taskStore.UpdateClaimedTaskMetadata(ctx, stale.Lease(), []byte(`{"stale":true}`)); err != sql.ErrNoRows {
			t.Fatalf("stale UpdateClaimedTaskMetadata = %v, want sql.ErrNoRows", err)
		}
		if owned, err := taskStore.HeartbeatTaskClaim(ctx, stale.Lease()); err != nil || owned {
			t.Fatalf("stale HeartbeatTaskClaim = (%v, %v), want (false, nil)", owned, err)
		}
		if err := migStore.UpdateMigrationTaskAndProgress(ctx, stale, 1, 10, 0, 0, 0); err != sql.ErrNoRows {
			t.Fatalf("stale UpdateMigrationTaskAndProgress = %v, want sql.ErrNoRows", err)
		}

		var status string
		if err := database.QueryRow(`SELECT status FROM tasks WHERE id = $1`, taskID).Scan(&status); err != nil || status != "RUNNING" {
			t.Fatalf("task status after stale writes = (%s, %v), want RUNNING", status, err)
		}

		if err := migStore.UpdateMigrationTaskAndProgress(ctx, current, 1, 10, 0, 0, 0); err != nil {
			t.Fatalf("current UpdateMigrationTaskAndProgress: %v", err)
		}
		if err := database.QueryRow(`SELECT status FROM tasks WHERE id = $1`, taskID).Scan(&status); err != nil || status != "COMPLETED" {
			t.Fatalf("task status after current write = (%s, %v), want COMPLETED", status, err)
		}
	})

	t.Run("sync task", func(t *testing.T) {
		database := newTestDatabaseWithUser(t)
		taskStore := NewTaskStore(database)
		syncStore := NewSyncStore(database)
		ctx := context.Background()

		var jobID, taskID string
		if err := database.QueryRow(`INSERT INTO fixture.sync_jobs (status, run_generation) VALUES ('RUNNING', 1) RETURNING id`).Scan(&jobID); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRow(`INSERT INTO fixture.tasks (sync_job_id, status, claim_epoch, pass_generation) VALUES ($1, 'RUNNING', 2, 1) RETURNING id`, jobID).Scan(&taskID); err != nil {
			t.Fatal(err)
		}

		stale := &Task{ID: taskID, SyncJobID: jobID, ClaimEpoch: 1, PassGeneration: 1, Status: "COMPLETED"}
		current := &Task{ID: taskID, SyncJobID: jobID, ClaimEpoch: 2, PassGeneration: 1, Status: "COMPLETED"}

		if owned, err := taskStore.HeartbeatSyncTaskClaim(ctx, stale.Lease(), 1); err != nil || owned {
			t.Fatalf("stale HeartbeatSyncTaskClaim = (%v, %v), want (false, nil)", owned, err)
		}
		if err := syncStore.UpdateClaimedSyncTaskStatus(ctx, stale); err != sql.ErrNoRows {
			t.Fatalf("stale UpdateClaimedSyncTaskStatus = %v, want sql.ErrNoRows", err)
		}
		if err := syncStore.UpdateSyncTaskStatusAndIncrementProgress(ctx, stale, 1, 1, 0, 0, 10); err != sql.ErrNoRows {
			t.Fatalf("stale UpdateSyncTaskStatusAndIncrementProgress = %v, want sql.ErrNoRows", err)
		}

		var status string
		if err := database.QueryRow(`SELECT status FROM tasks WHERE id = $1`, taskID).Scan(&status); err != nil || status != "RUNNING" {
			t.Fatalf("sync task status after stale writes = (%s, %v), want RUNNING", status, err)
		}

		if err := syncStore.UpdateSyncTaskStatusAndIncrementProgress(ctx, current, 1, 1, 0, 0, 10); err != nil {
			t.Fatalf("current UpdateSyncTaskStatusAndIncrementProgress: %v", err)
		}
		if err := database.QueryRow(`SELECT status FROM tasks WHERE id = $1`, taskID).Scan(&status); err != nil || status != "COMPLETED" {
			t.Fatalf("sync task status after current write = (%s, %v), want COMPLETED", status, err)
		}
	})
}
