package db

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
)

func insertReservationTask(t *testing.T, database *sql.DB, migration, task string) Lease {
	t.Helper()
	if _, err := database.Exec(`INSERT INTO fixture.migrations (id, status) VALUES ($1, 'RUNNING') ON CONFLICT DO NOTHING`, testID(migration)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO fixture.tasks (id, migration_id, status, claim_epoch) VALUES ($1, $2, 'RUNNING', 1)`, testID(task), testID(migration)); err != nil {
		t.Fatal(err)
	}
	return Lease{ID: testID(task), Epoch: 1}
}

func TestTargetPathReservationBelongsToOneTaskOfTheMigration(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx := context.Background()
	store := NewTaskStore(database)
	first := insertReservationTask(t, database, "migration", "first")
	second := insertReservationTask(t, database, "migration", "second")
	foreign := insertReservationTask(t, database, "other migration", "foreign")

	reserve := func(lease Lease, path string, want bool) {
		t.Helper()
		if got, err := store.ReserveClaimedTaskTargetPath(ctx, lease, path); err != nil || got != want {
			t.Errorf("reserve %.20q = (%v, %v), want (%v, nil)", path, got, err, want)
		}
	}
	long := "/" + strings.Repeat("long/", 2000)
	reserve(first, "/a.txt", true)
	reserve(first, long, true)
	reserve(second, "/a.txt", false)
	reserve(second, long, false)
	reserve(second, "/A.txt", true)
	reserve(foreign, "/a.txt", true)

	// The task fails and is claimed again for its retry.
	if _, err := database.Exec(`UPDATE tasks SET status = 'FAILED' WHERE id = $1`, first.ID); err != nil {
		t.Fatal(err)
	}
	reserve(second, "/a.txt", false)
	if _, err := database.Exec(`UPDATE tasks SET status = 'RUNNING', claim_epoch = 2 WHERE id = $1`, first.ID); err != nil {
		t.Fatal(err)
	}
	reserve(Lease{ID: first.ID, Epoch: 2}, "/a.txt", true)

	if _, err := database.Exec(`DELETE FROM tasks WHERE id = $1`, first.ID); err != nil {
		t.Fatal(err)
	}
	reserve(second, "/a.txt", true)
}

func TestParallelTargetPathReservationsHaveOneWinner(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	store := NewTaskStore(database)
	leases := make([]Lease, 8)
	for i := range leases {
		leases[i] = insertReservationTask(t, database, "migration", string(rune('a'+i)))
	}
	for _, path := range []string{"/1", "/2", "/3", "/4", "/5"} {
		var mu sync.Mutex
		var wg sync.WaitGroup
		winners := 0
		for _, lease := range leases {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, err := store.ReserveClaimedTaskTargetPath(context.Background(), lease, path)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					t.Errorf("reserve %s: %v", path, err)
				}
				if ok {
					winners++
				}
			}()
		}
		wg.Wait()
		if winners != 1 {
			t.Errorf("%s has %d owners, want 1", path, winners)
		}
	}
}
