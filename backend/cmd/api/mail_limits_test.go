package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"backend/internal/db"
)

func TestSnapshotSearchLimits(t *testing.T) {
	const target = "/api/backup/b-1/snapshots/snap-1/search"
	long := strings.Repeat("a", maxSnapshotSearchTermBytes+1)
	for _, body := range []string{`{"subject":"` + long + `"}`, `{"sender":"` + long + `"}`, fmt.Sprintf(`{"offset":%d}`, maxSnapshotSearchOffset+1)} {
		store := &fakeBackupSearchStore{fakeBackupAPIStore: &fakeBackupAPIStore{owned: true}}
		api, _ := newFakeBackupAPI(store)
		if rec := serveBackup(t, api, http.MethodPost, target, body); rec.Code != http.StatusBadRequest || store.called {
			t.Errorf("status = %d, searched = %v for %.30s", rec.Code, store.called, body)
		}
	}
	store := &fakeBackupSearchStore{fakeBackupAPIStore: &fakeBackupAPIStore{owned: true}}
	api, _ := newFakeBackupAPI(store)
	api.rateLimiter = blockAllFileRateLimiter{}
	rec := serveBackup(t, api, http.MethodPost, target, `{}`)
	assertAPIResponseError(t, rec, http.StatusTooManyRequests, ErrRateLimited, "search over the rate limit")
}

func TestNormalizeRestoreSnapshotPathsLimitsAndOverlaps(t *testing.T) {
	paths := make([]string, maxRestoreSelectedPaths)
	for i := range paths {
		paths[i] = fmt.Sprintf("INBOX/%d.eml", i)
	}
	if _, ok := normalizeRestoreSnapshotPaths(paths); !ok {
		t.Error("a selection at the limit was refused")
	}
	if _, ok := normalizeRestoreSnapshotPaths(append(paths, "one-more")); ok {
		t.Error("a selection above the limit was accepted")
	}
	for _, tc := range []struct {
		paths []string
		ok    bool
	}{
		{[]string{"a", "a-b", "a/c"}, false},
		{[]string{"a", "ab", "a-b/c"}, true},
		{[]string{"a", "/a"}, false},
	} {
		if _, ok := normalizeRestoreSnapshotPaths(tc.paths); ok != tc.ok {
			t.Errorf("%v: ok = %v, want %v", tc.paths, ok, tc.ok)
		}
	}
}

func TestCatchUpReportsTheActiveMigrationLimit(t *testing.T) {
	store := &catchUpFakeStore{fakeMigrationStore: newFakeMigrationStore(), catchUpErr: db.ErrTooManyActiveMigrations}
	store.migrations["m-1"] = db.Migration{ID: "m-1", UserID: sql.NullString{String: "user-1", Valid: true}, Status: "COMPLETED"}
	api := newMigrationAPI(migrationDependencies{store: store, rateLimiter: allowAllFileRateLimiter{}})
	mux := http.NewServeMux()
	api.registerRoutes(mux, headerAuthMiddleware)
	rec := performMigrationModuleRequest(mux, http.MethodPost, "/api/migration/m-1/catch-up", "user-1", "")
	assertAPIResponseError(t, rec, http.StatusConflict, ErrTooManyActiveMigrations, "catch-up over the limit")
}
