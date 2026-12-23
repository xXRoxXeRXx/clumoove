package db

import (
	"context"
	"testing"
)

func (d backupTestDatabase) mustExec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := d.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (d backupTestDatabase) requestDeletion(t *testing.T, jobID string) {
	t.Helper()
	if ok, err := NewBackupAPIStore(d.DB).RequestBackupRepositoryDeletionContext(context.Background(), jobID, d.userID); err != nil || !ok {
		t.Fatalf("request deletion = (%v, %v)", ok, err)
	}
}

// claimMaintenance returns the task that worker is given, or nil.
func (d backupTestDatabase) claimMaintenance(t *testing.T, worker string) *BackupMaintenance {
	t.Helper()
	task, err := NewBackupStore(d.DB).ClaimNextBackupMaintenanceForWorkerContext(context.Background(), worker)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// lapse lets the claim of a worker that no longer renews it run out.
func (d backupTestDatabase) lapse(t *testing.T, taskID string) {
	t.Helper()
	d.mustExec(t, `UPDATE backup_maintenance SET coordinator_lease_until = CURRENT_TIMESTAMP - INTERVAL '1 second' WHERE id = $1`, taskID)
}

func TestMaintenanceOfADeadWorkerIsTakenOver(t *testing.T) {
	for _, kind := range []string{"DELETE_REPOSITORY", "RETENTION", "COMPACTION", "VERIFY"} {
		t.Run(kind, func(t *testing.T) {
			database := newBackupTestDatabase(t)
			jobID := database.createJob(t)
			if kind == "DELETE_REPOSITORY" {
				database.requestDeletion(t, jobID)
			} else {
				database.mustExec(t, `INSERT INTO backup_maintenance (backup_job_id, kind, verify_mode) VALUES ($1, $2, CASE WHEN $2 = 'VERIFY' THEN 'FULL' END)`, jobID, kind)
			}
			first := database.claimMaintenance(t, "worker-1")
			if first == nil || first.Kind != kind {
				t.Fatalf("claimed %+v, want the %s task", first, kind)
			}
			if other := database.claimMaintenance(t, "worker-2"); other != nil {
				t.Fatalf("worker 2 claimed %+v while worker 1 holds the task", other)
			}

			database.lapse(t, first.ID)
			second := database.claimMaintenance(t, "worker-2")
			if second == nil || second.ID != first.ID {
				t.Fatalf("worker 2 claimed %+v, want the abandoned task", second)
			}

			// Worker 1 was only slow. It can no longer touch the task.
			ctx, store := context.Background(), NewBackupStore(database.DB)
			if held, err := store.RenewBackupMaintenanceContext(ctx, first.Lease()); err != nil || held {
				t.Errorf("renewal by the superseded worker = (%v, %v), want a lost claim", held, err)
			}
			if err := store.RetryBackupMaintenanceContext(ctx, first.Lease(), "OBSOLETE"); err != nil {
				t.Error(err)
			}
			if err := store.CompleteBackupMaintenanceContext(ctx, first.Lease()); err != nil {
				t.Error(err)
			}
			if held, err := store.RenewBackupMaintenanceContext(ctx, second.Lease()); err != nil || !held {
				t.Errorf("renewal by the new owner = (%v, %v), want it to hold the task", held, err)
			}
			if err := store.CompleteBackupMaintenanceContext(ctx, second.Lease()); err != nil {
				t.Error(err)
			}
			if held, err := store.RenewBackupMaintenanceContext(ctx, second.Lease()); err != nil || held {
				t.Errorf("renewal of a completed task = (%v, %v), want no claim", held, err)
			}
		})
	}
}

func TestDeactivatingAUserOnlyInterruptsARepositoryDeletion(t *testing.T) {
	database := newBackupTestDatabase(t)
	users := NewUserStore(database.DB)
	database.mustExec(t, `INSERT INTO users (email, password_hash, display_name, role) VALUES ('admin@example.test', 'hash', 'Admin', 'ADMIN')`)
	jobID := database.createJob(t)
	database.requestDeletion(t, jobID)
	first := database.claimMaintenance(t, "worker-1")

	if _, err := users.SuspendUser(database.userID); err != nil {
		t.Fatal(err)
	}
	if task := database.claimMaintenance(t, "worker-2"); task != nil {
		t.Fatalf("claimed %+v for a deactivated user", task)
	}

	if err := users.UpdateUserActive(database.userID, true); err != nil {
		t.Fatal(err)
	}
	resumed := database.claimMaintenance(t, "worker-2")
	if resumed == nil || resumed.Kind != "DELETE_REPOSITORY" || resumed.BackupJobID != jobID || resumed.ID == first.ID {
		t.Fatalf("claimed %+v after reactivation, want a new deletion task", resumed)
	}
	if again := database.claimMaintenance(t, "worker-3"); again != nil {
		t.Errorf("claimed a second deletion task %+v", again)
	}
	if deleted, err := NewBackupStore(database.DB).DeleteBackupJobAfterRepositoryCleanupContext(context.Background(), jobID); err != nil || !deleted {
		t.Fatalf("delete job = (%v, %v)", deleted, err)
	}
}

// A check that is being cancelled protects packs from deletion.
func TestCancelledCheckOfADeadWorkerReleasesItsPacks(t *testing.T) {
	database := newBackupTestDatabase(t)
	ctx, store, api := context.Background(), NewBackupStore(database.DB), NewBackupAPIStore(database.DB)
	jobID := database.createJob(t)
	path, hash, size, blocks := testPack("pack", testBlock("content"))
	if _, err := store.RecordBackupPackAndBlocksContext(ctx, jobID, path, hash, size, blocks); err != nil {
		t.Fatal(err)
	}
	checkID, err := api.CreateBackupVerifyContext(ctx, jobID, database.userID, BackupVerifyFull, nil)
	if err != nil {
		t.Fatal(err)
	}
	database.claimMaintenance(t, "worker-1")
	database.mustExec(t, `INSERT INTO backup_verify_targets (backup_maintenance_id, backup_pack_id, pack_remote_path, pack_sha256, pack_size_bytes) SELECT $1, id, remote_rel_path, sha256, size_bytes FROM backup_packs`, checkID)
	if ok, err := api.CancelBackupVerifyForOwnerContext(ctx, checkID, database.userID); err != nil || !ok {
		t.Fatalf("cancel check = (%v, %v)", ok, err)
	}
	database.requestDeletion(t, jobID)
	deletable := func() int {
		t.Helper()
		packs, err := store.ListBackupPacksForDeletionContext(ctx, jobID, 10)
		if err != nil {
			t.Fatal(err)
		}
		return len(packs)
	}
	database.claimMaintenance(t, "worker-2")
	if got := deletable(); got != 0 {
		t.Fatalf("deletable packs = %d while the check may still read them", got)
	}

	database.lapse(t, checkID)
	database.claimMaintenance(t, "worker-2")

	check, err := api.GetBackupVerifyForOwnerContext(ctx, checkID, database.userID)
	if err != nil {
		t.Fatal(err)
	}
	if check.State != "CANCELLED" || !check.FinishedAt.Valid || deletable() != 1 {
		t.Errorf("check = %s (finished %v) with %d deletable packs, want CANCELLED and 1", check.State, check.FinishedAt.Valid, deletable())
	}
}

// A superseded worker may still claim a target. Its check is not complete then.
func TestCheckIsNotCompletedWhileATargetIsClaimed(t *testing.T) {
	database := newBackupTestDatabase(t)
	ctx, store, api := context.Background(), NewBackupStore(database.DB), NewBackupAPIStore(database.DB)
	jobID := database.createJob(t)
	path, hash, size, _ := testPack("pack")
	database.mustExec(t, `INSERT INTO backup_packs (backup_job_id, remote_rel_path, sha256, size_bytes, state) VALUES ($1, $2, $3, $4, 'READY')`, jobID, path, hash, size)
	checkID, err := api.CreateBackupVerifyContext(ctx, jobID, database.userID, BackupVerifyFull, nil)
	if err != nil {
		t.Fatal(err)
	}
	check := database.claimMaintenance(t, "worker-1")
	database.mustExec(t, `INSERT INTO backup_verify_targets (backup_maintenance_id, backup_pack_id, pack_remote_path, pack_sha256, pack_size_bytes) SELECT $1, id, remote_rel_path, sha256, size_bytes FROM backup_packs`, checkID)
	stale, err := store.ClaimNextBackupVerifyTargetContext(ctx, checkID, "worker-0")
	if err != nil || stale == nil {
		t.Fatalf("claim target = (%v, %v)", stale, err)
	}
	if done, err := store.CompleteBackupVerifyContext(ctx, check.Lease()); err != nil || done {
		t.Fatalf("complete with a claimed target = (%v, %v), want it refused", done, err)
	}

	// Resuming the check frees the target, also from its previous owner.
	if err := store.SnapshotBackupVerifyTargetsContext(ctx, check.Lease(), jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteBackupVerifyTargetContext(ctx, stale.Lease(), true, 1, 1); err != nil {
		t.Fatal(err)
	}
	if done, err := store.CompleteBackupVerifyContext(ctx, check.Lease()); err != nil || done {
		t.Fatalf("complete with a pending target = (%v, %v), want it refused", done, err)
	}
	target, err := store.ClaimNextBackupVerifyTargetContext(ctx, checkID, "worker-1")
	if err != nil || target == nil {
		t.Fatalf("claim target again = (%v, %v)", target, err)
	}
	if _, err := store.CompleteBackupVerifyTargetContext(ctx, target.Lease(), true, 1, 1); err != nil {
		t.Fatal(err)
	}
	if done, err := store.CompleteBackupVerifyContext(ctx, check.Lease()); err != nil || !done {
		t.Fatalf("complete = (%v, %v)", done, err)
	}
}
