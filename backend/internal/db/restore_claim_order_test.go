package db

import (
	"context"
	"database/sql"
	"slices"
	"testing"
)

// When two items get the same target name, the first one keeps it. The preview is
// only right when it sees the items in the order in which the run claims them.
func TestRestoreRunClaimsItemsInPreviewOrder(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx := context.Background()
	jobID, runID, snapshotID := testID("restore"), testID("restore run"), testID("snapshot")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := database.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT INTO fixture.backup_jobs (id) VALUES ($1)`, testID("job"))
	exec(`INSERT INTO fixture.backup_runs (id, backup_job_id, generation) VALUES ($1, $2, 1)`, testID("run"), testID("job"))
	exec(`INSERT INTO fixture.backup_snapshots (id, backup_job_id, backup_run_id, state) VALUES ($1, $2, $3, 'READY')`, snapshotID, testID("job"), testID("run"))
	exec(`INSERT INTO fixture.backup_snapshot_items (backup_snapshot_id, relative_path, is_dir)
		SELECT $1, p, TRUE FROM unnest(ARRAY['docs', 'dOCS', 'DOCS', 'Docs', 'long name', 'a']) p`, snapshotID)
	exec(`INSERT INTO fixture.restore_jobs (id, backup_job_id) VALUES ($1, $2)`, jobID, testID("job"))
	exec(`INSERT INTO fixture.restore_runs (id, restore_job_id, generation, status) VALUES ($1, $2, 1, 'PLANNING')`, runID, jobID)

	selected := StringArray{""}
	items, err := listRestorePreviewItemsContext(ctx, database, &RestorePreview{BackupJobID: testID("job"), BackupSnapshotID: snapshotID, SelectedPaths: selected})
	if err != nil {
		t.Fatal(err)
	}
	var previewed []string
	for _, item := range items {
		previewed = append(previewed, item.RelativePath)
	}
	job := &RestoreJob{ID: jobID, BackupJobID: sql.NullString{String: testID("job"), Valid: true}, BackupSnapshotID: sql.NullString{String: snapshotID, Valid: true}, SelectedPaths: selected, TargetRoot: "/"}
	if _, err := planRestoreRunContext(ctx, database, job, &RestoreRun{ID: runID, Generation: 1}, nil); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE restore_runs SET status = 'RUNNING' WHERE id = $1`, runID)

	var claimed []string
	for range items {
		item, err := claimNextRestoreItemForWorkerContext(ctx, database, "worker")
		if err != nil {
			t.Fatal(err)
		}
		if item == nil {
			t.Fatalf("nothing left to claim after %q", claimed)
		}
		claimed = append(claimed, item.SnapshotRelativePath)
		exec(`UPDATE restore_items SET status = 'COMPLETED' WHERE id = $1`, item.ID)
	}
	if !slices.Equal(claimed, previewed) {
		t.Errorf("claimed %q, previewed %q", claimed, previewed)
	}
}
