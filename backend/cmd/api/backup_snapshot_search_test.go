package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"backend/internal/db"
)

type fakeBackupSearchStore struct {
	*fakeBackupAPIStore
	called    bool
	gotJobID  string
	gotSnapID string
	gotFilter db.BackupSnapshotSearchFilter
	page      db.BackupSnapshotSearchPage
	searchErr error
}

func (f *fakeBackupSearchStore) SearchBackupSnapshotItemsContext(_ context.Context, jobID, snapshotID string, filter db.BackupSnapshotSearchFilter) (db.BackupSnapshotSearchPage, error) {
	f.called = true
	f.gotJobID = jobID
	f.gotSnapID = snapshotID
	f.gotFilter = filter
	if f.searchErr != nil {
		return db.BackupSnapshotSearchPage{}, f.searchErr
	}
	return f.page, nil
}

func TestSearchBackupSnapshotItemsHandler(t *testing.T) {
	t.Run("rejects non-owned backup with 404 and does not search", func(t *testing.T) {
		store := &fakeBackupSearchStore{fakeBackupAPIStore: &fakeBackupAPIStore{owned: false}}
		api, _ := newFakeBackupAPI(store)
		rec := serveBackup(t, api, http.MethodPost, "/api/backup/b-foreign/snapshots/snap-1/search", `{"subject":"invoice"}`)
		assertAPIResponseError(t, rec, http.StatusNotFound, ErrBackupNotFound, "foreign backup search")
		if store.called {
			t.Fatal("SearchBackupSnapshotItemsContext must not be called when ownership check fails")
		}
	})

	t.Run("passes combined subject, sender, date range, and pagination to store", func(t *testing.T) {
		receivedAt := time.Date(2026, 2, 15, 14, 30, 0, 0, time.UTC)
		metaJSON, _ := json.Marshal(db.MailSnapshotMetadata{
			Folder:     "/INBOX",
			Subject:    "February Invoice",
			Sender:     "billing@acme.example",
			ReceivedAt: &receivedAt,
		})
		store := &fakeBackupSearchStore{
			fakeBackupAPIStore: &fakeBackupAPIStore{owned: true},
			page: db.BackupSnapshotSearchPage{
				Items: []db.BackupSnapshotItem{
					{
						RelativePath: "INBOX/1-42.eml",
						Name:         "1-42.eml",
						IsDir:        false,
						SizeBytes:    2048,
						Mtime:        &receivedAt,
						Metadata:     metaJSON,
						State:        "AVAILABLE",
					},
				},
				Limit:   25,
				Offset:  50,
				HasMore: true,
			},
		}
		api, _ := newFakeBackupAPI(store)
		body := `{"subject":"Invoice","sender":"billing@acme.example","from":"2026-02-01","to":"2026-02-28","limit":25,"offset":50}`
		rec := serveBackup(t, api, http.MethodPost, "/api/backup/b-1/snapshots/snap-1/search", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (%s), want 200", rec.Code, rec.Body.String())
		}
		if !store.called || store.gotJobID != "b-1" || store.gotSnapID != "snap-1" {
			t.Fatalf("store called=%v job=%q snap=%q", store.called, store.gotJobID, store.gotSnapID)
		}
		if store.gotFilter.Subject != "Invoice" || store.gotFilter.Sender != "billing@acme.example" {
			t.Fatalf("filter subject/sender = %q/%q", store.gotFilter.Subject, store.gotFilter.Sender)
		}
		wantFrom := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		wantTo := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		if store.gotFilter.From == nil || !store.gotFilter.From.Equal(wantFrom) {
			t.Fatalf("filter From = %v, want %v", store.gotFilter.From, wantFrom)
		}
		if store.gotFilter.To == nil || !store.gotFilter.To.Equal(wantTo) {
			t.Fatalf("filter To = %v, want %v", store.gotFilter.To, wantTo)
		}
		if store.gotFilter.Limit != 25 || store.gotFilter.Offset != 50 {
			t.Fatalf("filter Limit/Offset = %d/%d, want 25/50", store.gotFilter.Limit, store.gotFilter.Offset)
		}

		var got db.BackupSnapshotSearchPage
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(got.Items) != 1 || !got.HasMore || got.Items[0].RelativePath != "INBOX/1-42.eml" {
			t.Fatalf("response = %+v", got)
		}
	})

	t.Run("rejects invalid date range with INVALID_BODY", func(t *testing.T) {
		store := &fakeBackupSearchStore{fakeBackupAPIStore: &fakeBackupAPIStore{owned: true}}
		api, _ := newFakeBackupAPI(store)

		rec := serveBackup(t, api, http.MethodPost, "/api/backup/b-1/snapshots/snap-1/search", `{"from":"not-a-date"}`)
		assertAPIResponseError(t, rec, http.StatusBadRequest, ErrInvalidBody, "invalid from date")

		rec = serveBackup(t, api, http.MethodPost, "/api/backup/b-1/snapshots/snap-1/search", `{"from":"2026-03-10","to":"2026-03-01"}`)
		assertAPIResponseError(t, rec, http.StatusBadRequest, ErrInvalidBody, "from after to")
		if store.called {
			t.Fatal("store must not be called for invalid date range")
		}
	})

	t.Run("never writes search terms to logs on success or failure", func(t *testing.T) {
		var logged strings.Builder
		captureLog := func(_ *http.Request, format string, args ...any) {
			fmt.Fprintf(&logged, format+"\n", args...)
		}
		store := &fakeBackupSearchStore{
			fakeBackupAPIStore: &fakeBackupAPIStore{owned: true},
			searchErr:          errors.New("db query failed"),
		}
		api := newBackupAPI(backupDependencies{
			rateLimiter:   allowAllFileRateLimiter{},
			backups:       store,
			encryptionKey: testAPISecret,
			requestEnv: requestEnv{
				logf:  captureLog,
				infof: captureLog,
				warnf: captureLog,
				requireUserID: func(http.ResponseWriter, *http.Request) (string, bool) {
					return "user-1", true
				},
			},
		})
		mux := http.NewServeMux()
		api.registerRoutes(mux, func(h http.Handler) http.Handler { return h })

		req := httptest.NewRequest(
			http.MethodPost,
			"/api/backup/b-1/snapshots/snap-1/search",
			strings.NewReader(`{"subject":"Secret Payroll 2026","sender":"ceo@secret.example","from":"2026-01-01","to":"2026-12-31"}`),
		)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		assertAPIResponseError(t, rec, http.StatusInternalServerError, ErrInternalError, "store error")

		out := logged.String()
		for _, forbidden := range []string{"Secret Payroll 2026", "ceo@secret.example", "2026-01-01", "2026-12-31"} {
			if strings.Contains(out, forbidden) {
				t.Fatalf("log output leaked search term %q: %s", forbidden, out)
			}
		}
	})

	t.Run("accepts combined folders and single message paths in restore preview", func(t *testing.T) {
		paths, ok := normalizeRestoreSnapshotPaths([]string{"Sent", "INBOX/1-42.eml", "Archive/2026/3-99.eml"})
		if !ok {
			t.Fatal("expected combined folders and single messages to be valid")
		}
		want := []string{"Archive/2026/3-99.eml", "INBOX/1-42.eml", "Sent"}
		if strings.Join(paths, ",") != strings.Join(want, ",") {
			t.Fatalf("paths = %v, want %v", paths, want)
		}
	})
}
