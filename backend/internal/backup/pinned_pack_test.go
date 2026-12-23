package backup

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"backend/internal/db"
	"backend/internal/restore"
	"backend/internal/storage"
)

var keptContent = []byte("still needed")

// newInstallationToCompact backs up two files into one pack and then only one
// of them again, so that maintenance will compact the pack.
func newInstallationToCompact(t *testing.T, formatVersion int) (i *restoreTestInstallation, oldPack string) {
	t.Helper()
	i = newRestoreTestInstallation(t, formatVersion)
	i.exec(`UPDATE backup_jobs SET retention_count = 1 WHERE id = $1`, i.jobID)
	i.source.resources["/drop.txt"] = storage.CloudResource{Path: "/drop.txt", Size: 4}
	i.source.contents["/drop.txt"] = []byte("dead")
	i.exec(`UPDATE backup_jobs SET selected_paths = '["/drop.txt"]' WHERE id = $1`, i.jobID)
	i.backUp("keep.txt", keptContent)
	i.exec(`UPDATE backup_jobs SET selected_paths = '[]' WHERE id = $1`, i.jobID)
	i.backUp("keep.txt", keptContent)
	return i, i.packOf(keptContent)
}

// maintain lets a backup worker do all repository maintenance that is due.
func (i *restoreTestInstallation) maintain() {
	i.t.Helper()
	if err := i.tryMaintain(); err != nil {
		i.t.Fatal(err)
	}
}

func (i *restoreTestInstallation) tryMaintain() error {
	readers, err := restore.NewPackReaderLimiter(1)
	if err != nil {
		return err
	}
	coord, err := NewCoordinator(Config{Store: db.NewBackupStore(i.DB), Locker: noopAdvisoryLocker{}, OAuthLocker: stubLocker{}, MaxPackWriters: 1, PackReaders: readers, ProviderFactory: targetOnly(i.repository)})
	if err != nil {
		return err
	}
	for range 20 {
		worked, err := coord.PollOnce(context.Background())
		if err != nil {
			return err
		}
		if !worked {
			var code string
			_ = i.QueryRow(`SELECT error_code FROM backup_maintenance WHERE state = 'RETRY_WAIT' AND kind <> 'VERIFY'`).Scan(&code)
			if code != "" {
				return fmt.Errorf("maintenance failed: %s", code)
			}
			return nil
		}
	}
	return fmt.Errorf("maintenance did not settle")
}

func (i *restoreTestInstallation) assertPack(path, wantState string, wantFile bool) {
	i.t.Helper()
	var state string
	i.scan(`SELECT state FROM backup_packs WHERE remote_rel_path = $1`, []any{path}, &state)
	if _, stored := i.repository.files[path]; state != wantState || stored != wantFile {
		i.t.Errorf("pack = (%s, stored %v), want (%s, stored %v)", state, stored, wantState, wantFile)
	}
}

func forEachFormat(t *testing.T, run func(t *testing.T, formatVersion int)) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) { run(t, version) })
	}
}

func TestCompactionDeletesAnUnprotectedPack(t *testing.T) {
	forEachFormat(t, func(t *testing.T, version int) {
		i, oldPack := newInstallationToCompact(t, version)
		i.maintain()
		i.assertPack(oldPack, "DELETED", false)
		i.assertPack(i.packOf(keptContent), "READY", true)
	})
}

func TestCompactionKeepsAPackUntilTheRestoreThatNeedsItEnds(t *testing.T) {
	for name, end := range map[string]func(i *restoreTestInstallation, runID string){
		"completed": func(i *restoreTestInstallation, runID string) {
			i.pollAll()
			i.assertEnded(runID, "COMPLETED", "")
			i.assertRestored("keep.txt")
		},
		"cancelled": func(i *restoreTestInstallation, runID string) {
			if ok, err := db.NewRestoreAPIStore(i.DB).CancelRestoreRunForOwnerContext(context.Background(), runID, i.userID); err != nil || !ok {
				i.t.Fatalf("cancel = (%v, %v)", ok, err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			forEachFormat(t, func(t *testing.T, version int) {
				i, oldPack := newInstallationToCompact(t, version)
				runID := i.mustStart("keep.txt")
				i.poll() // plans the run

				i.maintain()
				if i.packOf(keptContent) == oldPack {
					t.Fatal("the pack was not compacted")
				}
				i.assertPack(oldPack, "DELETE_PENDING", true)

				end(i, runID)
				i.maintain()
				i.assertPack(oldPack, "DELETED", false)
				i.assertPack(i.packOf(keptContent), "READY", true)
			})
		})
	}
}

func TestCompactionKeepsAPackUntilTheCheckThatTargetsItEnds(t *testing.T) {
	forEachFormat(t, func(t *testing.T, version int) {
		i, oldPack := newInstallationToCompact(t, version)
		// The check pauses between two claims, as after 512 MiB of reading.
		var checkID string
		i.scan(`INSERT INTO backup_maintenance (backup_job_id, kind, verify_mode, state, next_retry_at) VALUES ($1, 'VERIFY', 'FULL', 'RETRY_WAIT', CURRENT_TIMESTAMP + INTERVAL '1 hour') RETURNING id`, []any{i.jobID}, &checkID)
		if err := db.NewBackupStore(i.DB).SnapshotBackupVerifyTargetsContext(context.Background(), checkID, i.jobID); err != nil {
			t.Fatal(err)
		}

		i.maintain()
		i.assertPack(oldPack, "DELETE_PENDING", true)

		i.exec(`UPDATE backup_maintenance SET next_retry_at = NULL WHERE id = $1`, checkID)
		i.maintain()
		var state string
		var missing, damaged int
		i.scan(`SELECT state, missing_packs, damaged_packs FROM backup_maintenance WHERE id = $1`, []any{checkID}, &state, &missing, &damaged)
		if state != "COMPLETED" || missing != 0 || damaged != 0 {
			t.Errorf("check = (%s, missing %d, damaged %d), want COMPLETED without findings", state, missing, damaged)
		}
		i.assertPack(oldPack, "DELETED", false)
	})
}

func TestCompactionAndRestorePlanningDoNotOverlap(t *testing.T) {
	// overlap holds a lock until first waits for it and second waits for first.
	overlap := func(i *restoreTestInstallation, block string, args []any, first, second func() error) {
		i.t.Helper()
		blocker, err := i.Begin()
		if err != nil {
			i.t.Fatal(err)
		}
		defer blocker.Rollback()
		if _, err := blocker.Exec(block, args...); err != nil {
			i.t.Fatal(err)
		}
		done := make(chan error, 2)
		var blockerPID int
		if err := blocker.QueryRow(`SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
			i.t.Fatal(err)
		}
		for waiting, work := range []func() error{first, second} {
			go func() { done <- work() }()
			for attempt := 0; ; attempt++ {
				var blocked int
				i.scan(`WITH RECURSIVE waiting(pid) AS (
					SELECT $1::int UNION SELECT a.pid FROM waiting w, pg_stat_activity a WHERE w.pid = ANY(pg_blocking_pids(a.pid))
				) SELECT COUNT(*) - 1 FROM waiting`, []any{blockerPID}, &blocked)
				if blocked == waiting+1 {
					break
				}
				select {
				case err := <-done:
					i.t.Fatalf("work %d ended with %v instead of waiting", waiting+1, err)
				case <-time.After(20 * time.Millisecond):
				}
				if attempt == 500 {
					i.t.Fatalf("work %d does not wait for a lock", waiting+1)
				}
			}
		}
		if err := blocker.Rollback(); err != nil {
			i.t.Fatal(err)
		}
		for range 2 {
			if err := <-done; err != nil {
				i.t.Fatal(err)
			}
		}
	}
	plan := func(i *restoreTestInstallation) func() error {
		return func() error { i.poll(); return nil }
	}
	forEachFormat(t, func(t *testing.T, version int) {
		t.Run("planning first", func(t *testing.T) {
			i, oldPack := newInstallationToCompact(t, version)
			runID := i.mustStart("keep.txt")
			// Planning has read the old locators and is about to pin the pack.
			overlap(i, `LOCK TABLE restore_pack_pins IN EXCLUSIVE MODE`, nil, plan(i), i.tryMaintain)
			i.assertPack(oldPack, "DELETE_PENDING", true)
			i.pollAll()
			i.assertEnded(runID, "COMPLETED", "")
			i.assertRestored("keep.txt")
		})
		t.Run("compaction first", func(t *testing.T) {
			i, oldPack := newInstallationToCompact(t, version)
			runID := i.mustStart("keep.txt")
			// Compaction is about to move the first block.
			hash := sha256.Sum256(keptContent)
			overlap(i, `SELECT 1 FROM backup_blocks WHERE sha256 = $1 FOR UPDATE`, []any{hash[:]}, i.tryMaintain, plan(i))
			i.assertPack(oldPack, "DELETED", false)
			i.pollAll()
			i.assertEnded(runID, "COMPLETED", "")
			i.assertRestored("keep.txt")
		})
	})
}
