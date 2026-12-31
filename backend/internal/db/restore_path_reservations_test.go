package db

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

// newReservationRun creates a run with items that are claimed for the first time.
func newReservationRun(t *testing.T, targetPaths map[string]string) (*sql.DB, func(query string, args ...any)) {
	t.Helper()
	database := newTestDatabaseWithUser(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := database.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT INTO fixture.restore_jobs (id) VALUES ($1)`, testID("restore"))
	exec(`INSERT INTO fixture.restore_runs (id, restore_job_id, generation, status) VALUES ($1, $2, 1, 'RUNNING')`, testID("run"), testID("restore"))
	for item, targetPath := range targetPaths {
		exec(`INSERT INTO fixture.restore_items (id, restore_run_id, snapshot_relative_path, is_dir, target_path, status, claim_epoch) VALUES ($1, $2, $3, FALSE, $4, 'RUNNING', 1)`, testID(item), testID("run"), item, targetPath)
	}
	return database, exec
}

func TestRestoreItemOwnsOneTargetPathReservation(t *testing.T) {
	database, _ := newReservationRun(t, map[string]string{"first": "/first", "second": "/second"})
	store := NewRestoreStore(database)
	reserve := func(item, targetPath string, want bool) {
		t.Helper()
		got, err := store.ReserveRestoreTargetPathContext(context.Background(), Lease{ID: testID(item), Epoch: 1}, testID("run"), targetPath, targetPath)
		if err != nil || got != want {
			t.Errorf("%s reserves %q = (%v, %v), want (%v, nil)", item, targetPath, got, err, want)
		}
	}

	reserve("first", "/A.txt", true)
	reserve("first", "/A.txt", true) // retry
	reserve("second", "/A.txt", false)
	reserve("second", "/a.txt", true)

	// A refused path leaves the old reservation in place.
	reserve("second", "/A.txt", false)
	reserve("first", "/a.txt", false)

	// A new path releases the old one.
	reserve("second", "/a (1).txt", true)
	reserve("first", "/a.txt", true)
	reserve("second", "/A.txt", true)
}

func TestLostClaimKeepsTheReservationOfTheSuccessor(t *testing.T) {
	database, exec := newReservationRun(t, map[string]string{"item": "/a.txt", "other": "/a (1).txt"})
	ctx := context.Background()
	store := NewRestoreStore(database)
	exec(`UPDATE restore_items SET claim_epoch = 2 WHERE id = $1`, testID("item"))
	if ok, err := store.ReserveRestoreTargetPathContext(ctx, Lease{ID: testID("item"), Epoch: 2}, testID("run"), "/a (1).txt", "/a (1).txt"); err != nil || !ok {
		t.Fatalf("successor reserves = (%v, %v)", ok, err)
	}
	if ok, err := store.ReserveRestoreTargetPathContext(ctx, Lease{ID: testID("item"), Epoch: 1}, testID("run"), "/a.txt", "/a.txt"); ok || !errors.Is(err, ErrRestoreItemClaimLost) {
		t.Errorf("old worker reserves = (%v, %v), want ErrRestoreItemClaimLost", ok, err)
	}
	if ok, err := store.ReserveRestoreTargetPathContext(ctx, Lease{ID: testID("other"), Epoch: 1}, testID("run"), "/a (1).txt", "/a (1).txt"); err != nil || ok {
		t.Errorf("other item reserves the path of the successor = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestReservationsOfOlderVersionsStillCount(t *testing.T) {
	database, exec := newReservationRun(t, map[string]string{"done": "/Report_1.txt", "retried": "/Notes.txt", "next": "/Report?1.txt"})
	store := NewRestoreStore(database)
	exec(`UPDATE restore_items SET status = 'COMPLETED' WHERE id = $1`, testID("done"))
	exec(`INSERT INTO restore_path_reservations (restore_run_id, canonical_path, restore_item_id) VALUES ($1, 'report_1.txt', $2), ($1, 'notes.txt', $3)`, testID("run"), testID("done"), testID("retried"))
	reserve := func(item, targetPath string, want bool) {
		t.Helper()
		got, err := store.ReserveRestoreTargetPathContext(context.Background(), Lease{ID: testID(item), Epoch: 1}, testID("run"), targetPath, targetPath)
		if err != nil || got != want {
			t.Errorf("%s reserves %q = (%v, %v), want (%v, nil)", item, targetPath, got, err, want)
		}
	}
	reserve("next", "/Report_1.txt", false)
	reserve("next", "/REPORT_1.txt", true) // another file on this target
	reserve("retried", "/Notes.txt", true)
}
