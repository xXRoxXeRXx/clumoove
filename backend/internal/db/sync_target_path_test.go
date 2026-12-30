package db

import (
	"context"
	"database/sql"
	"testing"
)

func TestSyncTargetPathsRoundTrip(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	jobID := testID("target-path")
	insertSyncClaimJob(t, database, jobID, "INDEXING")

	finalize := func(states ...*SyncState) map[string]string {
		t.Helper()
		if _, err := database.Exec(`UPDATE sync_jobs SET status = 'INDEXING' WHERE id = $1`, jobID); err != nil {
			t.Fatal(err)
		}
		var generation int
		if err := database.QueryRow(`SELECT run_generation FROM sync_jobs WHERE id = $1`, jobID).Scan(&generation); err != nil {
			t.Fatal(err)
		}
		if ok, err := finalizeEmptySyncJobPassWithStates(database, jobID, generation, "SUCCESS", nil, 0, 0, 0, 0, 0, states, nil); err != nil || !ok {
			t.Fatalf("finalize = %v, %v; want true, nil", ok, err)
		}
		stored, err := listSyncStateByJob(database, jobID)
		if err != nil {
			t.Fatal(err)
		}
		paths := make(map[string]string)
		for _, s := range stored {
			paths[s.RelPath] = s.TargetPath
		}
		return paths
	}

	got := finalize(&SyncState{SyncJobID: jobID, Side: "target", RelPath: "/a:b", TargetPath: "/a_b"}, &SyncState{SyncJobID: jobID, Side: "target", RelPath: "/c"})
	if got["/a:b"] != "/a_b" || got["/c"] != "" {
		t.Fatalf("target paths = %q", got)
	}
	got = finalize(&SyncState{SyncJobID: jobID, Side: "target", RelPath: "/a:b"})
	if got["/a:b"] != "" {
		t.Fatalf("target path after an update without one = %q, want it cleared", got["/a:b"])
	}

	tasks := []*Task{
		{ID: testID("mapped"), SyncJobID: jobID, FilePath: "/a:b", ResolvedTargetPath: "/backup/a_b", Status: "PENDING", ResourceType: "files", Metadata: []byte(`{}`)},
		{ID: testID("skipped"), SyncJobID: jobID, FilePath: "/a*b", Status: "SKIPPED", ErrorMessage: sql.NullString{String: "name taken", Valid: true}, ResourceType: "files", Metadata: []byte(`{}`)},
	}
	if err := bulkCreateSyncTasks(context.Background(), database, tasks); err != nil {
		t.Fatal(err)
	}
	mapped, err := getTask(t.Context(), database, testID("mapped"))
	if err != nil || mapped.ResolvedTargetPath != "/backup/a_b" || mapped.ErrorMessage.Valid {
		t.Fatalf("mapped task = %+v, %v", mapped, err)
	}
	items, total, err := getSyncErrorsContext(context.Background(), database, jobID, 10, 0)
	if err != nil || total != 1 || items[0].Path != "/a*b" || items[0].ErrorMessage != "name taken" {
		t.Fatalf("sync errors = %+v, %d, %v; want the skipped entry", items, total, err)
	}
}
