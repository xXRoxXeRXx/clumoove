package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"backend/internal/db"
)

type catchUpFakeStore struct {
	*fakeMigrationStore
	catchUpCalls []string
	catchUpErr   error
}

func (f *catchUpFakeStore) StartMigrationCatchUp(_ context.Context, id string) error {
	f.catchUpCalls = append(f.catchUpCalls, id)
	if f.catchUpErr != nil {
		return f.catchUpErr
	}
	m, ok := f.migrations[id]
	if !ok || len(m.SelectedMails) == 0 || (m.Status != "COMPLETED" && m.Status != "COMPLETED_WITH_ERRORS") {
		return db.ErrMigrationNotCatchUpEligible
	}
	m.Status = "INDEXING"
	m.DiscoveryComplete = false
	f.migrations[id] = m
	return nil
}

func (f *catchUpFakeStore) GetActiveTaskPaths(context.Context, string) ([]string, error) {
	return nil, nil
}

func (f *catchUpFakeStore) GetMigrationResourceStats(string) (*db.MigrationResourceStats, error) {
	return &db.MigrationResourceStats{}, nil
}

func TestMigrationCatchUpRoute(t *testing.T) {
	completedAt := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	newHarness := func(migs map[string]db.Migration) (http.Handler, *catchUpFakeStore, *[]string, *sync.Mutex, chan string) {
		store := &catchUpFakeStore{fakeMigrationStore: newFakeMigrationStore()}
		for id, m := range migs {
			store.migrations[id] = m
		}
		var mu sync.Mutex
		indexed := []string{}
		indexedCh := make(chan string, 4)
		api := newMigrationAPI(migrationDependencies{
			store:       store,
			rateLimiter: allowAllFileRateLimiter{},
			startIndexer: func(_ context.Context, id string) {
				mu.Lock()
				indexed = append(indexed, id)
				mu.Unlock()
				indexedCh <- id
			},
		})
		mux := http.NewServeMux()
		api.registerRoutes(mux, headerAuthMiddleware)
		return mux, store, &indexed, &mu, indexedCh
	}

	t.Run("owner starts catch-up on completed mail migration", func(t *testing.T) {
		mux, store, _, _, indexedCh := newHarness(map[string]db.Migration{
			"m-mail": {
				ID:            "m-mail",
				UserID:        sql.NullString{String: "user-1", Valid: true},
				Status:        "COMPLETED",
				SelectedMails: db.StringArray{"/INBOX"},
				UpdatedAt:     completedAt,
			},
		})

		rec := performMigrationModuleRequest(mux, http.MethodPost, "/api/migration/m-mail/catch-up", "user-1", "")
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
		}
		select {
		case gotID := <-indexedCh:
			if gotID != "m-mail" {
				t.Fatalf("indexed id = %q, want m-mail", gotID)
			}
		case <-time.After(time.Second):
			t.Fatal("startIndexer was not called")
		}
		if got := store.migrations["m-mail"].Status; got != "INDEXING" {
			t.Fatalf("migration status = %q, want INDEXING", got)
		}
	})

	t.Run("owner starts catch-up on completed-with-errors mail migration", func(t *testing.T) {
		mux, _, _, _, indexedCh := newHarness(map[string]db.Migration{
			"m-err": {
				ID:            "m-err",
				UserID:        sql.NullString{String: "user-1", Valid: true},
				Status:        "COMPLETED_WITH_ERRORS",
				SelectedMails: db.StringArray{"/INBOX"},
				UpdatedAt:     completedAt,
			},
		})

		rec := performMigrationModuleRequest(mux, http.MethodPost, "/api/migration/m-err/catch-up", "user-1", "")
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
		}
		select {
		case <-indexedCh:
		case <-time.After(time.Second):
			t.Fatal("startIndexer was not called")
		}
	})

	t.Run("rejects non-owner and missing migration with MIGRATION_NOT_OWNED", func(t *testing.T) {
		mux, store, _, _, _ := newHarness(map[string]db.Migration{
			"m-mail": {
				ID:            "m-mail",
				UserID:        sql.NullString{String: "user-1", Valid: true},
				Status:        "COMPLETED",
				SelectedMails: db.StringArray{"/INBOX"},
				UpdatedAt:     completedAt,
			},
		})

		rec := performMigrationModuleRequest(mux, http.MethodPost, "/api/migration/m-mail/catch-up", "user-2", "")
		assertAPIResponseError(t, rec, http.StatusForbidden, ErrMigrationNotOwned, "foreign catch-up")

		recMissing := performMigrationModuleRequest(mux, http.MethodPost, "/api/migration/m-missing/catch-up", "user-1", "")
		assertAPIResponseError(t, recMissing, http.StatusForbidden, ErrMigrationNotOwned, "missing catch-up")

		if len(store.catchUpCalls) != 0 {
			t.Fatalf("StartMigrationCatchUp called %v, want none", store.catchUpCalls)
		}
	})

	t.Run("rejects active and file migrations with MIGRATION_INVALID_STATE", func(t *testing.T) {
		mux, _, indexed, mu, _ := newHarness(map[string]db.Migration{
			"m-active": {
				ID:            "m-active",
				UserID:        sql.NullString{String: "user-1", Valid: true},
				Status:        "RUNNING",
				SelectedMails: db.StringArray{"/INBOX"},
				UpdatedAt:     completedAt,
			},
			"m-file": {
				ID:            "m-file",
				UserID:        sql.NullString{String: "user-1", Valid: true},
				Status:        "COMPLETED",
				SelectedPaths: db.StringArray{"/docs"},
				UpdatedAt:     completedAt,
			},
		})

		recActive := performMigrationModuleRequest(mux, http.MethodPost, "/api/migration/m-active/catch-up", "user-1", "")
		assertAPIResponseError(t, recActive, http.StatusConflict, ErrMigrationInvalidState, "active catch-up")

		recFile := performMigrationModuleRequest(mux, http.MethodPost, "/api/migration/m-file/catch-up", "user-1", "")
		assertAPIResponseError(t, recFile, http.StatusConflict, ErrMigrationInvalidState, "file catch-up")

		mu.Lock()
		gotIndexed := append([]string(nil), (*indexed)...)
		mu.Unlock()
		if len(gotIndexed) != 0 {
			t.Fatalf("startIndexer called for rejected migrations: %v", gotIndexed)
		}
	})

	t.Run("detail endpoint exposes catch-up action and deadline for completed mail migration", func(t *testing.T) {
		mux, _, _, _, _ := newHarness(map[string]db.Migration{
			"m-mail": {
				ID:            "m-mail",
				UserID:        sql.NullString{String: "user-1", Valid: true},
				Status:        "COMPLETED",
				SelectedMails: db.StringArray{"/INBOX"},
				UpdatedAt:     completedAt,
			},
			"m-run": {
				ID:            "m-run",
				UserID:        sql.NullString{String: "user-1", Valid: true},
				Status:        "RUNNING",
				SelectedMails: db.StringArray{"/INBOX"},
				UpdatedAt:     completedAt,
			},
		})

		rec := performMigrationModuleRequest(mux, http.MethodGet, "/api/migration/m-mail", "user-1", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET detail status = %d: %s", rec.Code, rec.Body.String())
		}
		var detail struct {
			AllowedActions        []string   `json:"allowed_actions"`
			SelectedMails         []string   `json:"selected_mails"`
			CatchUpAvailableUntil *time.Time `json:"catch_up_available_until"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if !slicesEqual(detail.AllowedActions, []string{"catch_up"}) {
			t.Fatalf("allowed_actions = %v, want [catch_up]", detail.AllowedActions)
		}
		if !slicesEqual(detail.SelectedMails, []string{"/INBOX"}) {
			t.Fatalf("selected_mails = %v, want [/INBOX]", detail.SelectedMails)
		}
		wantUntil := completedAt.Add(30 * 24 * time.Hour)
		if detail.CatchUpAvailableUntil == nil || !detail.CatchUpAvailableUntil.Equal(wantUntil) {
			t.Fatalf("catch_up_available_until = %v, want %v", detail.CatchUpAvailableUntil, wantUntil)
		}

		recRun := performMigrationModuleRequest(mux, http.MethodGet, "/api/migration/m-run", "user-1", "")
		if recRun.Code != http.StatusOK {
			t.Fatalf("GET active detail status = %d: %s", recRun.Code, recRun.Body.String())
		}
		var activeDetail struct {
			AllowedActions        []string   `json:"allowed_actions"`
			CatchUpAvailableUntil *time.Time `json:"catch_up_available_until"`
		}
		if err := json.Unmarshal(recRun.Body.Bytes(), &activeDetail); err != nil {
			t.Fatal(err)
		}
		if !slicesEqual(activeDetail.AllowedActions, []string{"pause", "cancel"}) {
			t.Fatalf("active allowed_actions = %v, want [pause cancel]", activeDetail.AllowedActions)
		}
		if activeDetail.CatchUpAvailableUntil != nil {
			t.Fatalf("active catch_up_available_until = %v, want nil", activeDetail.CatchUpAvailableUntil)
		}
	})
}
