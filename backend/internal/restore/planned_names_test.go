package restore

import (
	"context"
	"database/sql"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"

	"backend/internal/db"
	"backend/internal/dbtest"
	"backend/internal/storage"
	"backend/internal/targetpath"
)

// existingTree answers for a target that holds the given paths and ignores case.
type existingTree map[string]storage.CloudResource

func (e existingTree) FileExists(_ context.Context, _, targetPath string) (bool, int64, error) {
	_, ok := e[strings.ToLower(targetPath)]
	return ok, 0, nil
}

func (e existingTree) InspectResource(_ context.Context, _, targetPath string) (storage.CloudResource, error) {
	return e[strings.ToLower(targetPath)], nil
}

// The order in which the workers process the items must not decide which item keeps
// a shared name.
func TestSharedNamesDoNotDependOnTheOrderOfTheWorkers(t *testing.T) {
	states := map[string]string{
		"Docs/": "AVAILABLE", "docs/": "AVAILABLE", "Docs/y": "AVAILABLE", "docs/x": "AVAILABLE",
		"docs/N.txt": "AVAILABLE", "docs/n.txt": "AVAILABLE", "docs/Sub/": "AVAILABLE", "docs/sub/": "AVAILABLE", "docs/sub/z": "AVAILABLE",
		"A.txt": "AVAILABLE", "a.txt": "AVAILABLE", "B.txt": "UNSTABLE", "b.txt": "AVAILABLE",
	}
	for _, tt := range []struct {
		name, strategy string
		target         existingTree
		want           map[string]string
	}{
		{"folder exists, overwrite", "OVERWRITE", existingTree{"/r/docs": {Path: "/r/docs", IsDir: true}, "/r/docs/x": {Path: "/r/docs/x"}}, map[string]string{
			"Docs": "/r/Docs", "docs": "/r/docs (1)", "Docs/y": "/r/Docs/y", "docs/x": "/r/docs (1)/x",
			"docs/N.txt": "/r/docs (1)/N.txt", "docs/n.txt": "/r/docs (1)/n (1).txt",
			"docs/Sub": "/r/docs (1)/Sub", "docs/sub": "/r/docs (1)/sub (1)", "docs/sub/z": "/r/docs (1)/sub (1)/z",
			"A.txt": "/r/A.txt", "a.txt": "/r/a (1).txt", "b.txt": "/r/b.txt",
		}},
		// The contents keep their planned names when files at the target move their folder.
		{"files in the way, rename", "RENAME", existingTree{"/r/docs": {Path: "/r/docs"}, "/r/docs (1)": {Path: "/r/docs (1)"}, "/r/a.txt": {Path: "/r/a.txt"}}, map[string]string{
			"Docs": "/r/Docs (2)", "docs": "/r/docs (1) (1)", "Docs/y": "/r/Docs (2)/y", "docs/x": "/r/docs (1) (1)/x",
			"docs/N.txt": "/r/docs (1) (1)/N.txt", "docs/n.txt": "/r/docs (1) (1)/n (1).txt",
			"docs/Sub": "/r/docs (1) (1)/Sub", "docs/sub": "/r/docs (1) (1)/sub (1)", "docs/sub/z": "/r/docs (1) (1)/sub (1)/z",
			"A.txt": "/r/A (2).txt", "a.txt": "/r/a (1).txt", "b.txt": "/r/b.txt",
		}},
	} {
		for _, reverse := range []bool{false, true} {
			name := tt.name + ", in order"
			if reverse {
				name = tt.name + ", reversed"
			}
			t.Run(name, func(t *testing.T) {
				database, err := db.InitDB(dbtest.New(t), db.DefaultMaxConns)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = database.Close() })
				ctx := context.Background()
				userID, jobID, snapshotID := newRestorableSnapshot(t, database, "secret", states)
				store := db.NewRestoreStore(database)
				c := mustNewTestCoordinator(t, Config{Store: store})

				job := &db.RestoreJob{
					BackupJobID: sql.NullString{String: jobID, Valid: true}, BackupSnapshotID: sql.NullString{String: snapshotID, Valid: true},
					SelectedPaths: db.StringArray{""}, TargetProvider: "dropbox", TargetRoot: "/r", ConflictStrategy: tt.strategy,
				}
				if err := database.QueryRow(`INSERT INTO restore_jobs (user_id, source_backup_ref, source_snapshot_ref, target_provider, target_root, conflict_strategy, threads, config_fingerprint)
					VALUES ($1, $2, $3, 'dropbox', '/r', $4, 16, decode(repeat('00', 32), 'hex')) RETURNING id`, userID, jobID, snapshotID, tt.strategy).Scan(&job.ID); err != nil {
					t.Fatal(err)
				}
				run := &db.RestoreRun{Generation: 1}
				if err := database.QueryRow(`INSERT INTO restore_runs (restore_job_id, generation, status) VALUES ($1, 1, 'PLANNING') RETURNING id`, job.ID).Scan(&run.ID); err != nil {
					t.Fatal(err)
				}
				if err := c.planRun(ctx, job, run); err != nil {
					t.Fatal(err)
				}

				got := map[string]string{}
				for {
					// Everything that may run at the same time.
					var claimed []*db.RestoreItem
					for {
						item, err := store.ClaimNextRestoreItemForWorkerContext(ctx, "worker")
						if err != nil {
							t.Fatal(err)
						}
						if item == nil {
							break
						}
						claimed = append(claimed, item)
					}
					if len(claimed) == 0 {
						break
					}
					if reverse {
						slices.Reverse(claimed)
					}
					for _, item := range claimed {
						for range 2 { // The second time is a retry before the item was written.
							req := restorePathRequest("dropbox", "/r", tt.strategy, item.TargetPath, item.IsDir)
							req.Target, req.Inspector = tt.target, tt.target
							req.Reservations = itemReservations{coordinator: c, item: item, provider: "dropbox"}
							res, err := targetpath.Resolve(ctx, req)
							if err != nil {
								t.Fatal(err)
							}
							if previous, ok := got[item.SnapshotRelativePath]; ok && previous != res.TargetPath {
								t.Errorf("retry moves %q from %q to %q", item.SnapshotRelativePath, previous, res.TargetPath)
							}
							got[item.SnapshotRelativePath] = res.TargetPath
						}
					}
					if _, err := database.Exec(`UPDATE restore_items SET status = 'COMPLETED' WHERE status = 'RUNNING'`); err != nil {
						t.Fatal(err)
					}
				}
				if !maps.Equal(got, tt.want) {
					t.Errorf("run restores to %q, want %q", got, tt.want)
				}

				items, err := store.ListRestorePreviewItemsContext(ctx, &db.RestorePreview{BackupJobID: jobID, BackupSnapshotID: snapshotID, SelectedPaths: job.SelectedPaths})
				if err != nil {
					t.Fatal(err)
				}
				paths, err := planPaths(ctx, "dropbox", "/r", tt.strategy, false, items)
				if err != nil {
					t.Fatal(err)
				}
				paths.useTarget(tt.target)
				previewed := map[string]string{}
				for _, item := range items {
					if unavailable(item) {
						continue
					}
					outcome, err := paths.resolve(ctx, item)
					if err != nil {
						t.Fatal(err)
					}
					previewed[item.RelativePath] = outcome.target
				}
				if !maps.Equal(previewed, tt.want) {
					t.Errorf("preview shows %q, want %q", previewed, tt.want)
				}

				// Every item holds the reservation of its own path.
				rows, err := database.Query(`SELECT i.snapshot_relative_path, r.canonical_path FROM restore_path_reservations r JOIN restore_items i ON i.id = r.restore_item_id`)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				reserved := 0
				for ; rows.Next(); reserved++ {
					var item, key string
					if err := rows.Scan(&item, &key); err != nil {
						t.Fatal(err)
					}
					if want := strings.ToLower(tt.want[item]); path.Join("/", key) != want {
						t.Errorf("%q reserves %q, want %q", item, key, want)
					}
				}
				if err := rows.Err(); err != nil || reserved != len(tt.want) {
					t.Errorf("%d reservations (%v), want %d", reserved, err, len(tt.want))
				}
			})
		}
	}
}
