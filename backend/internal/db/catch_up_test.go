package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestAllowedMigrationActionsForCatchUp(t *testing.T) {
	mailSelection := StringArray{"/INBOX"}
	fileSelection := StringArray{"/docs"}

	cases := []struct {
		name string
		mig  Migration
		want []JobAction
	}{
		{
			name: "completed mail migration offers catch-up",
			mig:  Migration{Status: "COMPLETED", SelectedMails: mailSelection},
			want: []JobAction{JobActionCatchUp},
		},
		{
			name: "completed with errors mail migration offers catch-up",
			mig:  Migration{Status: "COMPLETED_WITH_ERRORS", SelectedMails: mailSelection},
			want: []JobAction{JobActionCatchUp},
		},
		{
			name: "running mail migration does not offer catch-up",
			mig:  Migration{Status: "RUNNING", SelectedMails: mailSelection},
			want: []JobAction{JobActionPause, JobActionCancel},
		},
		{
			name: "indexing mail migration does not offer catch-up",
			mig:  Migration{Status: "INDEXING", SelectedMails: mailSelection},
			want: []JobAction{JobActionPause, JobActionCancel},
		},
		{
			name: "paused mail migration does not offer catch-up",
			mig:  Migration{Status: "PAUSED", SelectedMails: mailSelection},
			want: []JobAction{JobActionResume, JobActionCancel},
		},
		{
			name: "failed mail migration does not offer catch-up",
			mig:  Migration{Status: "FAILED", SelectedMails: mailSelection},
			want: []JobAction{},
		},
		{
			name: "cancelled mail migration does not offer catch-up",
			mig:  Migration{Status: "CANCELLED", SelectedMails: mailSelection},
			want: []JobAction{},
		},
		{
			name: "completed file migration does not offer catch-up",
			mig:  Migration{Status: "COMPLETED", SelectedPaths: fileSelection},
			want: []JobAction{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := AllowedMigrationActionsFor(tc.mig)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("AllowedMigrationActionsFor() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMigrationJSONCatchUpAvailableUntil(t *testing.T) {
	completedAt := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	wantUntil := completedAt.Add(30 * 24 * time.Hour)

	decode := func(m Migration) (actions []string, until *time.Time) {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			AllowedActions        []string   `json:"allowed_actions"`
			CatchUpAvailableUntil *time.Time `json:"catch_up_available_until"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out.AllowedActions, out.CatchUpAvailableUntil
	}

	t.Run("completed mail migration includes catch-up action and 30-day deadline", func(t *testing.T) {
		actions, until := decode(Migration{
			Status:        "COMPLETED",
			SelectedMails: StringArray{"/INBOX"},
			UpdatedAt:     completedAt,
		})
		if !reflect.DeepEqual(actions, []string{"catch_up"}) {
			t.Fatalf("allowed_actions = %v, want [catch_up]", actions)
		}
		if until == nil || !until.Equal(wantUntil) {
			t.Fatalf("catch_up_available_until = %v, want %v", until, wantUntil)
		}
	})

	t.Run("completed with errors mail migration includes catch-up action and 30-day deadline", func(t *testing.T) {
		actions, until := decode(Migration{
			Status:        "COMPLETED_WITH_ERRORS",
			SelectedMails: StringArray{"/INBOX"},
			UpdatedAt:     completedAt,
		})
		if !reflect.DeepEqual(actions, []string{"catch_up"}) {
			t.Fatalf("allowed_actions = %v, want [catch_up]", actions)
		}
		if until == nil || !until.Equal(wantUntil) {
			t.Fatalf("catch_up_available_until = %v, want %v", until, wantUntil)
		}
	})

	t.Run("active mail migration omits catch-up deadline", func(t *testing.T) {
		actions, until := decode(Migration{
			Status:        "RUNNING",
			SelectedMails: StringArray{"/INBOX"},
			UpdatedAt:     completedAt,
		})
		if !reflect.DeepEqual(actions, []string{"pause", "cancel"}) {
			t.Fatalf("allowed_actions = %v, want [pause cancel]", actions)
		}
		if until != nil {
			t.Fatalf("catch_up_available_until = %v, want nil", until)
		}
	})

	t.Run("completed file migration omits catch-up action and deadline", func(t *testing.T) {
		actions, until := decode(Migration{
			Status:        "COMPLETED",
			SelectedPaths: StringArray{"/docs"},
			UpdatedAt:     completedAt,
		})
		if len(actions) != 0 {
			t.Fatalf("allowed_actions = %v, want []", actions)
		}
		if until != nil {
			t.Fatalf("catch_up_available_until = %v, want nil", until)
		}
	})
}

func TestStartMigrationCatchUpAndGCProtection(t *testing.T) {
	database := newTestDatabase(t)
	store := NewMigrationStore(database)
	ctx := context.Background()

	var userID string
	if err := database.QueryRow(`INSERT INTO users (email, password_hash, display_name) VALUES ('catchup@example.test', 'hash', 'Catch Up') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	newMailMigration := func(status string) string {
		t.Helper()
		id, err := store.CreateMigration(&Migration{
			UserID:                  sql.NullString{String: userID, Valid: true},
			SourceURL:               "imaps://source.example.test:993",
			SourceUsername:          "alice@source.example.test",
			SourcePasswordEncrypted: "enc",
			SourceProvider:          "imap",
			TargetURL:               "imaps://target.example.test:993",
			TargetUsername:          "alice@target.example.test",
			TargetPasswordEncrypted: "enc",
			TargetProvider:          "imap",
			TargetDir:               "/",
			Status:                  status,
			ConflictStrategy:        "SKIP",
			Threads:                 4,
			SelectedMails:           StringArray{"/INBOX"},
		})
		if err != nil {
			t.Fatalf("CreateMigration: %v", err)
		}
		return id
	}

	t.Run("completed mail migration transitions to INDEXING and keeps existing tasks", func(t *testing.T) {
		id := newMailMigration("INDEXING")
		if _, err := store.CreateMigrationTaskWhileIndexingClaim(&Task{
			MigrationID:  id,
			ResourceType: "mails",
			FilePath:     "/INBOX/1:1",
			FileSize:     128,
			Status:       "COMPLETED",
		}, 0); err != nil {
			t.Fatalf("CreateMigrationTaskWhileIndexingClaim: %v", err)
		}
		if _, err := database.Exec(`UPDATE migrations SET status = 'COMPLETED', discovery_complete = TRUE WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}

		if err := store.StartMigrationCatchUp(ctx, id); err != nil {
			t.Fatalf("StartMigrationCatchUp: %v", err)
		}

		mig, err := store.GetMigration(id)
		if err != nil {
			t.Fatal(err)
		}
		if mig.Status != "INDEXING" || mig.DiscoveryComplete {
			t.Fatalf("status=%s discovery_complete=%v, want INDEXING false", mig.Status, mig.DiscoveryComplete)
		}
		keys, err := store.MigrationIndexedTaskKeys(id)
		if err != nil {
			t.Fatal(err)
		}
		if !keys["mails:/INBOX/1:1"] {
			t.Fatalf("existing task key lost during catch-up start: %v", keys)
		}
	})

	t.Run("completed with errors mail migration can start catch-up", func(t *testing.T) {
		id := newMailMigration("COMPLETED_WITH_ERRORS")
		if err := store.StartMigrationCatchUp(ctx, id); err != nil {
			t.Fatalf("StartMigrationCatchUp: %v", err)
		}
	})

	t.Run("active migration rejects catch-up", func(t *testing.T) {
		for _, status := range []string{"INDEXING", "RUNNING", "PAUSED", "FAILED", "CANCELLED"} {
			id := newMailMigration(status)
			err := store.StartMigrationCatchUp(ctx, id)
			if !errors.Is(err, ErrMigrationNotCatchUpEligible) {
				t.Errorf("status %s: err = %v, want ErrMigrationNotCatchUpEligible", status, err)
			}
		}
	})

	t.Run("GC does not remove migration while catch-up run is active", func(t *testing.T) {
		activeID := newMailMigration("COMPLETED")
		expiredID := newMailMigration("COMPLETED")

		// The trigger would overwrite every backdated updated_at.
		if _, err := database.Exec(`ALTER TABLE migrations DISABLE TRIGGER update_migrations_updated_at`); err != nil {
			t.Fatal(err)
		}
		// Backdate both to 31 days ago.
		if _, err := database.Exec(`UPDATE migrations SET updated_at = NOW() - INTERVAL '31 days' WHERE id IN ($1, $2)`, activeID, expiredID); err != nil {
			t.Fatal(err)
		}
		// Start catch-up on activeID, then even backdate updated_at again to prove status protects it.
		if err := store.StartMigrationCatchUp(ctx, activeID); err != nil {
			t.Fatalf("StartMigrationCatchUp: %v", err)
		}
		if _, err := database.Exec(`UPDATE migrations SET updated_at = NOW() - INTERVAL '31 days' WHERE id = $1`, activeID); err != nil {
			t.Fatal(err)
		}

		deleted, err := store.DeleteOldMigrations()
		if err != nil {
			t.Fatalf("DeleteOldMigrations: %v", err)
		}
		if deleted != 1 {
			t.Fatalf("DeleteOldMigrations deleted %d rows, want 1", deleted)
		}
		if _, err := store.GetMigration(activeID); err != nil {
			t.Fatalf("active catch-up migration should not be deleted: %v", err)
		}
		if exists, err := store.MigrationExistsContext(ctx, expiredID); err != nil || exists {
			t.Fatalf("expired completed migration should be deleted: exists=%v err=%v", exists, err)
		}
	})
}
