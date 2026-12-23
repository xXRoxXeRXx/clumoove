package db

import (
	"context"
	"testing"
	"time"
)

func TestUpdateNextRunAtIfUnchangedDoesNotOverwriteReschedule(t *testing.T) {
	database := newTestDatabaseWithUser(t)

	t.Run("advances unchanged schedule", func(t *testing.T) {
		initialNextRun := time.Now().UTC().Add(-time.Minute)
		if _, err := database.Exec(`INSERT INTO fixture.schedules (id, task_type, task_id, next_run_at) VALUES ($1, 'sync', gen_random_uuid(), $2)`, testID("unchanged-schedule"), initialNextRun); err != nil {
			t.Fatalf("insert schedule: %v", err)
		}
		var observedNextRun time.Time
		if err := database.QueryRow(`SELECT next_run_at FROM schedules WHERE id = $1`, testID("unchanged-schedule")).Scan(&observedNextRun); err != nil {
			t.Fatalf("read schedule: %v", err)
		}

		wantNextRun := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
		advanced, err := updateNextRunAtIfUnchangedContext(context.Background(), database, testID("unchanged-schedule"), observedNextRun, wantNextRun)
		if err != nil {
			t.Fatalf("conditionally advance unchanged schedule: %v", err)
		}
		if !advanced {
			t.Fatal("unchanged schedule was not advanced")
		}

		var got time.Time
		if err := database.QueryRow(`SELECT next_run_at FROM schedules WHERE id = $1`, testID("unchanged-schedule")).Scan(&got); err != nil {
			t.Fatalf("read advanced next run: %v", err)
		}
		if !got.Equal(wantNextRun) {
			t.Errorf("next_run_at = %s, want advanced value %s", got, wantNextRun)
		}
	})

	t.Run("does not overwrite reschedule", func(t *testing.T) {
		staleNextRun := time.Now().UTC().Add(-time.Minute)
		if _, err := database.Exec(`INSERT INTO fixture.schedules (id, task_type, task_id, next_run_at) VALUES ($1, 'sync', gen_random_uuid(), $2)`, testID("rescheduled-schedule"), staleNextRun); err != nil {
			t.Fatalf("insert schedule: %v", err)
		}
		var observedNextRun time.Time
		if err := database.QueryRow(`SELECT next_run_at FROM schedules WHERE id = $1`, testID("rescheduled-schedule")).Scan(&observedNextRun); err != nil {
			t.Fatalf("read schedule: %v", err)
		}

		rescheduledNextRun := time.Now().UTC().Add(5 * time.Minute).Truncate(time.Microsecond)
		if err := updateNextRunAtContext(context.Background(), database, testID("rescheduled-schedule"), rescheduledNextRun); err != nil {
			t.Fatalf("reschedule: %v", err)
		}
		advanced, err := updateNextRunAtIfUnchangedContext(context.Background(), database, testID("rescheduled-schedule"), observedNextRun, time.Now().UTC().Add(24*time.Hour))
		if err != nil {
			t.Fatalf("conditionally advance stale schedule: %v", err)
		}
		if advanced {
			t.Fatal("stale schedule advancement overwrote a newer reschedule")
		}

		var got time.Time
		if err := database.QueryRow(`SELECT next_run_at FROM schedules WHERE id = $1`, testID("rescheduled-schedule")).Scan(&got); err != nil {
			t.Fatalf("read rescheduled next run: %v", err)
		}
		if !got.Equal(rescheduledNextRun) {
			t.Errorf("next_run_at = %s, want rescheduled value %s", got, rescheduledNextRun)
		}
	})
}
