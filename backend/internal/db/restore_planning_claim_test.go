package db

import (
	"context"
	"testing"
)

// A worker that planned for too long must not touch the run of its successor.
func TestStaleWorkerCannotEndPlanningOfAnotherWorker(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := database.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT INTO fixture.restore_jobs (id) VALUES ($1)`, testID("job"))
	exec(`INSERT INTO fixture.restore_runs (id, restore_job_id, generation, status) VALUES ($1, $2, 1, 'QUEUED')`, testID("run"), testID("job"))
	claim := func(worker string) *RestoreRun {
		t.Helper()
		_, run, err := claimNextQueuedRestoreRunForWorkerContext(ctx, database, worker)
		if err != nil || run == nil {
			t.Fatalf("claim = (%v, %v)", run, err)
		}
		return run
	}
	first := claim("first")
	exec(`UPDATE restore_runs SET coordinator_lease_until = CURRENT_TIMESTAMP - INTERVAL '1 second'`)
	if err := recoverStaleRestorePlanningContext(ctx, database); err != nil {
		t.Fatal(err)
	}
	second := claim("second")

	if failed, err := failRestoreRunPlanningContext(ctx, database, first, "RESTORE_PLANNING_FAILED"); err != nil || failed {
		t.Errorf("first worker: failed = (%v, %v), want false", failed, err)
	}
	if failed, err := failRestoreRunPlanningContext(ctx, database, second, "RESTORE_PLANNING_FAILED"); err != nil || !failed {
		t.Errorf("second worker: failed = (%v, %v), want true", failed, err)
	}
}
