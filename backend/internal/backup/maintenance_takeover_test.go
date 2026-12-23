package backup

import (
	"context"
	"testing"
	"time"

	"backend/internal/db"
	"backend/internal/restore"
)

// interruptedTarget runs before and after once around the first use of it.
type interruptedTarget struct {
	*minimalBackupTarget
	beforeExists, afterDelete func()
}

func runOnce(hook *func()) {
	if run := *hook; run != nil {
		*hook = nil
		run()
	}
}

func (t *interruptedTarget) FileExists(ctx context.Context, item, path string) (bool, int64, error) {
	runOnce(&t.beforeExists)
	return t.minimalBackupTarget.FileExists(ctx, item, path)
}

func (t *interruptedTarget) DeleteFile(ctx context.Context, item, path string) error {
	err := t.minimalBackupTarget.DeleteFile(ctx, item, path)
	runOnce(&t.afterDelete)
	return err
}

// stalledWorker neither renews its claim nor holds the repository lock.
func (i *restoreTestInstallation) stalledWorker(target TargetProvider) *Coordinator {
	i.t.Helper()
	readers, err := restore.NewPackReaderLimiter(1)
	if err != nil {
		i.t.Fatal(err)
	}
	c := mustNewTestCoordinator(i.t, Config{Store: db.NewBackupStore(i.DB), Locker: noopAdvisoryLocker{}, PackReaders: readers, ProviderFactory: targetOnly(target)})
	c.maintenanceRenewal = time.Hour
	return c
}

func (i *restoreTestInstallation) createCheck() (checkID string) {
	i.t.Helper()
	checkID, err := db.NewBackupAPIStore(i.DB).CreateBackupVerifyContext(context.Background(), i.jobID, i.userID, db.BackupVerifyFull, nil)
	if err != nil {
		i.t.Fatal(err)
	}
	return checkID
}

// claimTask takes the next task for a worker that then does nothing.
func (i *restoreTestInstallation) claimTask(worker string) *db.BackupMaintenance {
	i.t.Helper()
	task, err := db.NewBackupStore(i.DB).ClaimNextBackupMaintenanceForWorkerContext(context.Background(), worker)
	if err != nil || task == nil {
		i.t.Fatalf("claim = (%v, %v)", task, err)
	}
	return task
}

func (i *restoreTestInstallation) lapseClaims() {
	i.t.Helper()
	i.exec(`UPDATE backup_maintenance SET coordinator_lease_until = CURRENT_TIMESTAMP - INTERVAL '1 second' WHERE state = 'RUNNING'`)
}

// startCheck claims a new check and lists the packs it covers.
func (i *restoreTestInstallation) startCheck() *db.BackupMaintenance {
	i.t.Helper()
	i.createCheck()
	task := i.claimTask("worker-1")
	if err := db.NewBackupStore(i.DB).SnapshotBackupVerifyTargetsContext(context.Background(), task.Lease(), i.jobID); err != nil {
		i.t.Fatal(err)
	}
	return task
}

func TestCheckCoversThePackItsKilledWorkerWasReading(t *testing.T) {
	forEachFormat(t, func(t *testing.T, version int) {
		i := newRestoreTestInstallation(t, version)
		i.backUpOnly(map[string]string{"x.txt": "x"})
		i.repository.files[i.packOf([]byte("x"))][40] ^= 1
		check := i.startCheck()
		if target, err := db.NewBackupStore(i.DB).ClaimNextBackupVerifyTargetContext(context.Background(), check.ID, "worker-1"); err != nil || target == nil {
			t.Fatalf("claim target = (%v, %v)", target, err)
		}
		i.lapseClaims()

		i.maintain()

		var state string
		var damaged int
		i.scan(`SELECT state, damaged_packs FROM backup_maintenance WHERE id = $1`, []any{check.ID}, &state, &damaged)
		if state != "COMPLETED" || damaged != 1 {
			t.Errorf("check = (%s, damaged %d), want the damage to be found", state, damaged)
		}
	})
}

func TestSupersededCheckWorkerDoesNotTouchTheCheck(t *testing.T) {
	forEachFormat(t, func(t *testing.T, version int) {
		i := newRestoreTestInstallation(t, version)
		i.backUpOnly(map[string]string{"x.txt": "x"})
		checkID := i.createCheck()
		first := i.stalledWorker(&interruptedTarget{minimalBackupTarget: i.repository, beforeExists: func() {
			i.lapseClaims()
			i.claimTask("worker-2")
			i.exec(`UPDATE backup_maintenance SET coordinator_lease_until = '2100-01-01' WHERE id = $1`, checkID)
		}})

		i.wait("first worker", i.startPoll(first))

		var state, cursor string
		var generation int
		var processed int64
		var leaseKept bool
		i.scan(`SELECT state, coordinator_generation, processed_bytes, cursor::text, coordinator_lease_until = '2100-01-01' FROM backup_maintenance WHERE id = $1`, []any{checkID}, &state, &generation, &processed, &cursor, &leaseKept)
		if state != "RUNNING" || generation != 2 || processed != 0 || cursor != "{}" || !leaseKept {
			t.Errorf("check = (%s, generation %d, processed %d, cursor %s, lease kept %v), want only the claim of worker 2", state, generation, processed, cursor, leaseKept)
		}
	})
}

func TestRepositoryIsDeletedAfterItsCheckWasCancelled(t *testing.T) {
	for name, cancel := range map[string]func(i *restoreTestInstallation, checkID string){
		"by the owner": func(i *restoreTestInstallation, checkID string) {
			if ok, err := db.NewBackupAPIStore(i.DB).CancelBackupVerifyForOwnerContext(context.Background(), checkID, i.userID); err != nil || !ok {
				i.t.Fatalf("cancel = (%v, %v)", ok, err)
			}
		},
		"by deactivating the user": func(i *restoreTestInstallation, _ string) {
			users := db.NewUserStore(i.DB)
			i.exec(`INSERT INTO users (email, password_hash, display_name, role) VALUES ('admin@example.test', 'hash', 'Admin', 'ADMIN')`)
			if _, err := users.SuspendUser(i.userID); err != nil {
				i.t.Fatal(err)
			}
			if err := users.UpdateUserActive(i.userID, true); err != nil {
				i.t.Fatal(err)
			}
		},
		"before pins were released": func(i *restoreTestInstallation, checkID string) {
			i.exec(`UPDATE backup_maintenance SET state = 'CANCELLED' WHERE id = $1`, checkID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			forEachFormat(t, func(t *testing.T, version int) {
				i := newRestoreTestInstallation(t, version)
				i.backUpOnly(map[string]string{"x.txt": "x"})
				check := i.startCheck()
				i.exec(`UPDATE backup_maintenance SET state = 'RETRY_WAIT' WHERE id = $1`, check.ID)
				cancel(i, check.ID)
				if name != "before pins were released" {
					if pins := i.count(`SELECT COUNT(backup_pack_id) FROM backup_verify_targets`); pins != 0 {
						t.Errorf("the cancelled check still pins %d packs", pins)
					}
				}

				i.requestDeletion()
				i.maintain()
				i.assertRepositoryGone()
			})
		})
	}
}

func TestBackupDoesNotReuseAPackWhoseDeletionWasInterrupted(t *testing.T) {
	forEachFormat(t, func(t *testing.T, version int) {
		i := newRestoreTestInstallation(t, version)
		i.exec(`UPDATE backup_jobs SET retention_count = 1 WHERE id = $1`, i.jobID)
		i.backUpOnly(map[string]string{"x.txt": "version A"})
		oldPack := i.packOf([]byte("version A"))
		i.backUp("x.txt", []byte("another version"))
		ctx, kill := context.WithCancel(context.Background())
		first := i.stalledWorker(&interruptedTarget{minimalBackupTarget: i.repository, afterDelete: kill})
		_, _ = first.PollOnce(ctx)
		if _, stored := i.repository.files[oldPack]; stored {
			t.Fatal("the first worker did not delete the pack")
		}

		i.backUp("x.txt", []byte("version A"))
		i.exec(`UPDATE backup_maintenance SET next_retry_at = NULL`)
		i.lapseClaims()
		i.maintain()

		i.assertPack(i.packOf([]byte("version A")), "READY", true)
		if waiting := i.count(`SELECT COUNT(*) FROM backup_packs WHERE state = 'DELETE_PENDING'`); waiting != 0 {
			t.Errorf("%d packs still wait for deletion", waiting)
		}
		i.assertRestores("x.txt")
	})
}

// An unencrypted pack can return to the path a superseded worker still wants to
// delete.
func TestSupersededWorkerKeepsAPackThatWasStoredAgain(t *testing.T) {
	forEachFormat(t, func(t *testing.T, version int) {
		i := newRestoreTestInstallation(t, version)
		i.exec(`UPDATE backup_jobs SET retention_count = 1 WHERE id = $1`, i.jobID)
		i.backUpOnly(map[string]string{"x.txt": "old"})
		i.backUp("x.txt", []byte("version A"))
		i.exec(`UPDATE backup_maintenance SET state = 'CANCELLED' WHERE state = 'PENDING'`)
		i.backUp("x.txt", []byte("another version"))
		// Two packs can go. The worker stalls at the first one.
		first := i.stalledWorker(&interruptedTarget{minimalBackupTarget: i.repository, beforeExists: func() {
			i.lapseClaims()
			i.maintain()
			i.backUp("x.txt", []byte("version A"))
		}})

		i.wait("first worker", i.startPoll(first))

		i.maintain()
		i.assertPack(i.packOf([]byte("version A")), "READY", true)
		i.assertRestores("x.txt")
	})
}
