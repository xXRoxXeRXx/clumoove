package backup

import (
	"context"
	"testing"

	"backend/internal/db"
)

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

// startCheck claims a new check and lists the packs it covers.
func (i *restoreTestInstallation) startCheck() *db.BackupMaintenance {
	i.t.Helper()
	i.createCheck()
	task := i.claimTask("worker-1")
	if err := db.NewBackupStore(i.DB).SnapshotBackupVerifyTargetsContext(context.Background(), task.ID, i.jobID); err != nil {
		i.t.Fatal(err)
	}
	return task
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
