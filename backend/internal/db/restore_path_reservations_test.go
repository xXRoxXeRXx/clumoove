package db

import (
	"context"
	"testing"
)

func TestRestoreItemOwnsOneTargetPathReservation(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx := context.Background()
	store := NewRestoreStore(database)
	runID := testID("restore run")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := database.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT INTO fixture.restore_jobs (id) VALUES ($1)`, testID("restore"))
	exec(`INSERT INTO fixture.restore_runs (id, restore_job_id, generation, status) VALUES ($1, $2, 1, 'RUNNING')`, runID, testID("restore"))
	for _, item := range []string{"first", "second"} {
		exec(`INSERT INTO fixture.restore_items (id, restore_run_id, snapshot_relative_path, is_dir, target_path, status) VALUES ($1, $2, $3, FALSE, $3, 'RUNNING')`, testID(item), runID, item)
	}
	reserve := func(item, pathKey string, want bool) {
		t.Helper()
		if got, err := store.ReserveRestoreTargetPathContext(ctx, runID, testID(item), pathKey); err != nil || got != want {
			t.Errorf("%s reserves %q = (%v, %v), want (%v, nil)", item, pathKey, got, err, want)
		}
	}

	reserve("first", "/A.txt", true)
	reserve("first", "/A.txt", true) // retry
	reserve("second", "/A.txt", false)
	reserve("second", "/a.txt", true)

	// A refused path leaves the old reservation in place.
	reserve("second", "/A.txt", false)
	reserve("first", "/a.txt", false)

	// A new path releases the old one. This also happens when a run continues
	// whose reservations an older version stored in lower case.
	reserve("second", "/a (1).txt", true)
	reserve("first", "/a.txt", true)
	reserve("second", "/A.txt", true)
}
