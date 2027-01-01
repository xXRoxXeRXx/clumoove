package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"backend/internal/db"
)

func TestCreateBackupResourceType(t *testing.T) {
	t.Run("omitted resource_type defaults to files", func(t *testing.T) {
		c := newCreationTest(t)
		rec := c.create(map[string]any{"unencrypted": true})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (%s), want 200", rec.Code, rec.Body.String())
		}
		if c.store.created == nil || c.store.created.ResourceType != db.DefaultBackupResourceType {
			t.Fatalf("created.ResourceType = %q, want %q", c.store.created.ResourceType, db.DefaultBackupResourceType)
		}
	})

	t.Run("explicit files resource_type succeeds", func(t *testing.T) {
		c := newCreationTest(t)
		rec := c.create(map[string]any{"unencrypted": true, "resource_type": "files"})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (%s), want 200", rec.Code, rec.Body.String())
		}
		if c.store.created == nil || c.store.created.ResourceType != "files" {
			t.Fatalf("created.ResourceType = %q, want %q", c.store.created.ResourceType, "files")
		}
	})

	t.Run("non-files resource_type is rejected", func(t *testing.T) {
		c := newCreationTest(t)
		rec := c.create(map[string]any{"unencrypted": true, "resource_type": "mails"})
		assertAPIResponseError(t, rec, http.StatusBadRequest, ErrInvalidResourceType, "non-files backup resource_type")
		if c.store.created != nil {
			t.Fatal("job must not be created for unsupported resource_type")
		}
	})
}

func TestCreateRestorePreviewChecksBackupJobResourceType(t *testing.T) {
	store := &fakeBackupAPIStore{
		owned: true,
		job: &db.BackupJob{
			ID:             "b-cal",
			UserID:         "user-1",
			SourceProvider: "nextcloud",
			TargetProvider: "webdav",
			ResourceType:   "calendars",
			TargetDir:      "/Backups",
		},
	}
	api := newBackupAPI(backupDependencies{
		backups:       store,
		encryptionKey: testAPISecret,
		rateLimiter:   &scopedRateLimiter{blocked: map[string]bool{}},
		requestEnv: requestEnv{
			logf:  func(*http.Request, string, ...any) {},
			infof: func(*http.Request, string, ...any) {},
			warnf: func(*http.Request, string, ...any) {},
			requireUserID: func(http.ResponseWriter, *http.Request) (string, bool) {
				return "user-1", true
			},
			writeAudit: func(*http.Request, db.AuditAction, string, string, map[string]interface{}) {},
		},
	})
	mux := http.NewServeMux()
	api.registerRoutes(mux, func(h http.Handler) http.Handler { return h })

	// webdav does not support "calendars" as a resource type, so restoring a
	// "calendars" backup into webdav must be rejected with PROVIDER_UNSUPPORTED.
	req := httptest.NewRequest(http.MethodPost, "/api/backup/b-cal/snapshots/snap-1/restore/previews", strings.NewReader(`{
		"target_provider": "webdav",
		"target_url": "https://tgt.example.test",
		"target_username": "alice",
		"target_password": "secret",
		"selected_paths": ["/personal"],
		"target_root": "/Restored"
	}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assertAPIResponseError(t, rec, http.StatusBadRequest, ErrProviderUnsupported, "restore target unsupported for job resource type")
}
