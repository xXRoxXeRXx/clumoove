package db

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
)

// Names may contain the wildcards of LIKE. "a_b" must not stand for "aXb".
func TestRestorePathsAreNotPatterns(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx := context.Background()
	jobID, runID, snapshotID := testID("restore"), testID("restore run"), testID("snapshot")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := database.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	paths := func(query string) string {
		t.Helper()
		var got sql.NullString
		if err := database.QueryRow(`SELECT string_agg(p, '|' ORDER BY p COLLATE "C") FROM (` + query + `) q(p)`).Scan(&got); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return got.String
	}
	exec(`INSERT INTO fixture.backup_jobs (id) VALUES ($1)`, testID("job"))
	exec(`INSERT INTO fixture.backup_runs (id, backup_job_id, generation) VALUES ($1, $2, 1)`, testID("run"), testID("job"))
	exec(`INSERT INTO fixture.backup_snapshots (id, backup_job_id, backup_run_id, state) VALUES ($1, $2, $3, 'READY')`, snapshotID, testID("job"), testID("run"))
	exec(`INSERT INTO fixture.backup_snapshot_items (backup_snapshot_id, relative_path, is_dir)
		SELECT $1, p, TRUE FROM unnest(ARRAY['a_b', 'a_b/in', 'aXb', 'aXb/out', 'c%', 'c%/in', 'cXd', 'cXd/out', 'e\f', 'e\f/in']) p`, snapshotID)
	exec(`INSERT INTO fixture.restore_jobs (id, backup_job_id) VALUES ($1, $2)`, jobID, testID("job"))
	exec(`INSERT INTO fixture.restore_runs (id, restore_job_id, generation, status) VALUES ($1, $2, 1, 'PLANNING')`, runID, jobID)

	selected := StringArray{"a_b", "c%", `e\f`}
	const want = `a_b|a_b/in|c%|c%/in|e\f|e\f/in`
	items, err := listRestorePreviewItemsContext(ctx, database, &RestorePreview{BackupJobID: testID("job"), BackupSnapshotID: snapshotID, SelectedPaths: selected})
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, item := range items {
		listed = append(listed, item.RelativePath)
	}
	slices.Sort(listed)
	if got := strings.Join(listed, "|"); got != want {
		t.Errorf("preview: %s, want %s", got, want)
	}
	job := &RestoreJob{ID: jobID, BackupJobID: sql.NullString{String: testID("job"), Valid: true}, BackupSnapshotID: sql.NullString{String: snapshotID, Valid: true}, SelectedPaths: selected, TargetRoot: "/"}
	if _, err := planRestoreRunContext(ctx, database, job, &RestoreRun{ID: runID, Generation: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if got := paths(`SELECT snapshot_relative_path FROM restore_items`); got != want {
		t.Errorf("planned: %s, want %s", got, want)
	}

	// The remaining queries work on the items of a run that has both names.
	exec(`DELETE FROM restore_items`)
	exec(`UPDATE restore_runs SET status = 'RUNNING' WHERE id = $1`, runID)
	exec(`INSERT INTO fixture.restore_items (id, restore_run_id, snapshot_relative_path, is_dir, target_path, status, claim_epoch) VALUES
		($2, $1, 'a_b', TRUE, '/a_b', 'RUNNING', 1), (gen_random_uuid(), $1, 'a_b/in', FALSE, '/a_b/in', 'PENDING', 0),
		(gen_random_uuid(), $1, 'aXb/out', FALSE, '/aXb/out', 'PENDING', 0)`, runID, testID("dir"))
	if err := setRestoreDirectoryTargetPathContext(ctx, database, Lease{ID: testID("dir"), Epoch: 1}, runID, "a_b", "/a_b (1)"); err != nil {
		t.Fatal(err)
	}
	if got := paths(`SELECT target_path FROM restore_items`); got != "/aXb/out|/a_b (1)|/a_b (1)/in" {
		t.Errorf("targets after rename: %s", got)
	}
	item, err := claimNextRestoreItemForWorkerContext(ctx, database, "worker")
	if err != nil {
		t.Fatal(err)
	}
	if item == nil || item.SnapshotRelativePath != "aXb/out" {
		t.Errorf("claimed %+v, want aXb/out while a_b is running", item)
	}
	exec(`UPDATE restore_items SET status = 'PENDING' WHERE snapshot_relative_path = 'aXb/out'`)
	exec(`UPDATE restore_items SET status = 'FAILED' WHERE is_dir`)
	if _, err := skipBlockedRestoreItemsContext(ctx, database); err != nil {
		t.Fatal(err)
	}
	if got := paths(`SELECT snapshot_relative_path FROM restore_items WHERE status = 'SKIPPED'`); got != "a_b/in" {
		t.Errorf("skipped: %s, want a_b/in", got)
	}
}
