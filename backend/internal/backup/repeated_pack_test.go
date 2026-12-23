package backup

import (
	"context"
	"maps"
	"slices"
	"testing"

	"backend/internal/db"
	"backend/internal/storage"
)

// backUpOnly makes files the whole source, runs the job, and does the
// maintenance that follows.
func (i *restoreTestInstallation) backUpOnly(files map[string]string) {
	i.t.Helper()
	names := slices.Sorted(maps.Keys(files))
	i.exec(`UPDATE backup_jobs SET selected_paths = '[]' WHERE id = $1`, i.jobID)
	for _, name := range names[1:] {
		i.source.resources["/"+name] = storage.CloudResource{Path: "/" + name, Size: int64(len(files[name]))}
		i.source.contents["/"+name] = []byte(files[name])
		i.exec(`UPDATE backup_jobs SET selected_paths = selected_paths || to_jsonb($2::text) WHERE id = $1`, i.jobID, "/"+name)
	}
	i.backUp(names[0], []byte(files[names[0]]))
	i.maintain()
}

func (i *restoreTestInstallation) check() {
	i.t.Helper()
	if _, err := db.NewBackupAPIStore(i.DB).CreateBackupVerifyContext(context.Background(), i.jobID, i.userID, db.BackupVerifyFull, nil); err != nil {
		i.t.Fatal(err)
	}
	i.maintain()
}

func (i *restoreTestInstallation) assertRestores(name string) {
	i.t.Helper()
	runID := i.mustStart(name)
	i.pollAll()
	var status string
	i.scan(`SELECT status FROM restore_runs WHERE id = $1`, []any{runID}, &status)
	if status != "COMPLETED" {
		i.t.Errorf("restore of %s = %s, want COMPLETED", name, status)
	}
	i.assertRestored(name)
}

func (i *restoreTestInstallation) count(query string) (n int) {
	i.t.Helper()
	i.scan(query, nil, &n)
	return n
}

func TestContentThatReturnsAfterRetentionIsBackedUpAgain(t *testing.T) {
	forEachFormat(t, func(t *testing.T, version int) {
		i := newRestoreTestInstallation(t, version)
		i.exec(`UPDATE backup_jobs SET retention_count = 1 WHERE id = $1`, i.jobID)
		a, b := map[string]string{"x.txt": "version A"}, map[string]string{"x.txt": "another version"}
		i.backUpOnly(a)
		firstPack := i.packOf([]byte("version A"))
		i.backUpOnly(b)
		i.assertPack(firstPack, "DELETED", false)

		i.backUpOnly(a)

		i.assertPack(i.packOf([]byte("version A")), "READY", true)
		i.assertRestores("x.txt")
	})
}

func TestCompactionMayRecreateADeletedPack(t *testing.T) {
	forEachFormat(t, func(t *testing.T, version int) {
		i := newRestoreTestInstallation(t, version)
		i.exec(`UPDATE backup_jobs SET retention_count = 1 WHERE id = $1`, i.jobID)
		i.backUpOnly(map[string]string{"x.txt": "x"})
		i.backUpOnly(map[string]string{"z.txt": "z"})
		i.backUpOnly(map[string]string{"x.txt": "x", "y.txt": "y"})

		i.backUpOnly(map[string]string{"x.txt": "x"})

		i.assertPack(i.packOf([]byte("x")), "READY", true)
		i.assertRestores("x.txt")
	})
}

func TestBackupReplacesDamagedBlocks(t *testing.T) {
	files := map[string]string{"x.txt": "damaged content"}
	for name, breakPack := range map[string]func(i *restoreTestInstallation, path string){
		"changed": func(i *restoreTestInstallation, path string) { i.repository.files[path][40] ^= 1 },
		"missing": func(i *restoreTestInstallation, path string) { delete(i.repository.files, path) },
	} {
		t.Run(name, func(t *testing.T) {
			forEachFormat(t, func(t *testing.T, version int) {
				i := newRestoreTestInstallation(t, version)
				i.backUpOnly(files)
				breakPack(i, i.packOf([]byte("damaged content")))
				i.check()
				if damaged := i.count(`SELECT COUNT(*) FROM backup_snapshots WHERE state = 'DAMAGED'`); damaged != 1 {
					t.Fatalf("damaged snapshots = %d, want 1", damaged)
				}

				i.backUpOnly(files)

				i.assertPack(i.packOf([]byte("damaged content")), "READY", true)
				i.check()
				// The verdict on the old snapshot stays; the new one is intact.
				if damaged, ready := i.count(`SELECT COUNT(*) FROM backup_snapshots WHERE state = 'DAMAGED'`), i.count(`SELECT COUNT(*) FROM backup_snapshots WHERE state = 'READY'`); damaged != 1 || ready != 1 {
					t.Errorf("snapshots = %d damaged, %d ready, want 1 and 1", damaged, ready)
				}
				if keys := i.count(`SELECT COUNT(*) FROM backup_data_keys`); keys != version-1 {
					t.Errorf("data keys = %d, want only the one in use", keys)
				}
				i.assertRestores("x.txt")
			})
		})
	}
}

// A damaged snapshot does not protect its other packs, but still names their
// blocks after retention has deleted them.
func TestBackupReplacesBlocksOfADamagedSnapshotWhosePackIsGone(t *testing.T) {
	forEachFormat(t, func(t *testing.T, version int) {
		i := newRestoreTestInstallation(t, version)
		i.backUpOnly(map[string]string{"x.txt": "x"})
		i.backUpOnly(map[string]string{"x.txt": "x", "y.txt": "y"})
		delete(i.repository.files, i.packOf([]byte("x")))
		i.check()
		i.backUpOnly(map[string]string{"z.txt": "z"})
		i.assertPack(i.packOf([]byte("y")), "DELETED", false)

		i.backUpOnly(map[string]string{"x.txt": "x", "y.txt": "y"})

		i.assertRestores("x.txt")
		i.assertRestores("y.txt")

		i.requestDeletion()
		i.maintain()
		i.assertRepositoryGone()
	})
}
