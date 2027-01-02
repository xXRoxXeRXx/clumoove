package main

import (
	"context"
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

	t.Run("unsupported resource_type is rejected", func(t *testing.T) {
		c := newCreationTest(t)
		rec := c.create(map[string]any{"unencrypted": true, "resource_type": "calendars"})
		assertAPIResponseError(t, rec, http.StatusBadRequest, ErrInvalidResourceType, "unsupported backup resource_type")
		if c.store.created != nil {
			t.Fatal("job must not be created for unsupported resource_type")
		}
	})

	t.Run("mails resource_type on file source is rejected", func(t *testing.T) {
		c := newCreationTest(t)
		rec := c.create(map[string]any{"unencrypted": true, "resource_type": "mails"})
		assertAPIResponseError(t, rec, http.StatusBadRequest, ErrProviderUnsupported, "mails backup on file source")
		if c.store.created != nil {
			t.Fatal("job must not be created for mails on file source")
		}
	})

	t.Run("mail backup with explicit mails resource_type succeeds", func(t *testing.T) {
		c := newCreationTest(t)
		rec := c.create(map[string]any{
			"source_profile_id": "p-imap",
			"target_profile_id": "p-tgt",
			"selected_paths":    []string{"/"},
			"unencrypted":       true,
			"resource_type":     "mails",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (%s), want 200", rec.Code, rec.Body.String())
		}
		if c.store.created == nil || c.store.created.ResourceType != db.MailBackupResourceType {
			t.Fatalf("created.ResourceType = %q, want %q", c.store.created.ResourceType, db.MailBackupResourceType)
		}
	})

	t.Run("mail backup with omitted resource_type defaults to mails", func(t *testing.T) {
		c := newCreationTest(t)
		rec := c.create(map[string]any{
			"source_profile_id": "p-imap",
			"target_profile_id": "p-tgt",
			"selected_paths":    []string{"/"},
			"unencrypted":       true,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (%s), want 200", rec.Code, rec.Body.String())
		}
		if c.store.created == nil || c.store.created.ResourceType != db.MailBackupResourceType {
			t.Fatalf("created.ResourceType = %q, want %q", c.store.created.ResourceType, db.MailBackupResourceType)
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

type mailRestorePreviewBackupStore struct {
	*fakeBackupAPIStore
	restorable bool
}

func (s *mailRestorePreviewBackupStore) BackupSnapshotRestorableContext(context.Context, string, string) (bool, error) {
	return s.restorable, nil
}

type mailRestorePreviewStore struct {
	db.RestoreAPIStore
	created *db.RestorePreview
}

func (s *mailRestorePreviewStore) CreateRestorePreviewContext(_ context.Context, preview *db.RestorePreview) (string, error) {
	s.created = preview
	return "preview-mail-1", nil
}

func TestCreateMailRestorePreview(t *testing.T) {
	newMailPreviewMux := func(job *db.BackupJob) (*http.ServeMux, *mailRestorePreviewStore) {
		bStore := &mailRestorePreviewBackupStore{
			fakeBackupAPIStore: &fakeBackupAPIStore{owned: true, job: job},
			restorable:         true,
		}
		rStore := &mailRestorePreviewStore{}
		api := newBackupAPI(backupDependencies{
			backups:       bStore,
			restores:      rStore,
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
		return mux, rStore
	}

	mailJob := &db.BackupJob{
		ID:             "b-mail",
		UserID:         "user-1",
		SourceProvider: "imap",
		TargetProvider: "webdav",
		ResourceType:   db.MailBackupResourceType,
		TargetDir:      "/Backups",
	}

	t.Run("accepts imap target with default SKIP strategy and 4 threads", func(t *testing.T) {
		mux, rStore := newMailPreviewMux(mailJob)
		req := httptest.NewRequest(http.MethodPost, "/api/backup/b-mail/snapshots/snap-1/restore/previews", strings.NewReader(`{
			"target_provider": "imap",
			"target_url": "imaps://mail.example.test:993",
			"target_username": "alice@example.test",
			"target_password": "secret",
			"selected_paths": [""],
			"target_root": "/Restored 2027-01-01"
		}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d (%s), want 202", rec.Code, rec.Body.String())
		}
		if rStore.created == nil {
			t.Fatal("expected restore preview to be created")
		}
		if rStore.created.ConflictStrategy != "SKIP" {
			t.Fatalf("ConflictStrategy = %q, want SKIP", rStore.created.ConflictStrategy)
		}
		if rStore.created.Threads != 4 {
			t.Fatalf("Threads = %d, want 4", rStore.created.Threads)
		}
		if rStore.created.TargetRoot != "/Restored 2027-01-01" {
			t.Fatalf("TargetRoot = %q, want /Restored 2027-01-01", rStore.created.TargetRoot)
		}
	})

	for _, strategy := range []string{"OVERWRITE", "RENAME"} {
		t.Run("rejects "+strategy+" for mail restore", func(t *testing.T) {
			mux, _ := newMailPreviewMux(mailJob)
			req := httptest.NewRequest(http.MethodPost, "/api/backup/b-mail/snapshots/snap-1/restore/previews", strings.NewReader(`{
				"target_provider": "imap",
				"target_url": "imaps://mail.example.test:993",
				"target_username": "alice@example.test",
				"target_password": "secret",
				"selected_paths": [""],
				"target_root": "/Restored 2027-01-01",
				"conflict_strategy": "`+strategy+`"
			}`))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			assertAPIResponseError(t, rec, http.StatusBadRequest, ErrConflictStrategyInvalid, "mail restore "+strategy)
		})
	}

	t.Run("rejects file storage target for mail backup", func(t *testing.T) {
		mux, _ := newMailPreviewMux(mailJob)
		req := httptest.NewRequest(http.MethodPost, "/api/backup/b-mail/snapshots/snap-1/restore/previews", strings.NewReader(`{
			"target_provider": "webdav",
			"target_url": "https://tgt.example.test",
			"target_username": "alice",
			"target_password": "secret",
			"selected_paths": [""],
			"target_root": "/Restored 2027-01-01"
		}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		assertAPIResponseError(t, rec, http.StatusBadRequest, ErrProviderUnsupported, "file target for mail backup")
	})

	t.Run("rejects mail target for file backup", func(t *testing.T) {
		fileJob := &db.BackupJob{
			ID:             "b-file",
			UserID:         "user-1",
			SourceProvider: "nextcloud",
			TargetProvider: "webdav",
			ResourceType:   db.DefaultBackupResourceType,
			TargetDir:      "/Backups",
		}
		mux, _ := newMailPreviewMux(fileJob)
		req := httptest.NewRequest(http.MethodPost, "/api/backup/b-file/snapshots/snap-1/restore/previews", strings.NewReader(`{
			"target_provider": "imap",
			"target_url": "imaps://mail.example.test:993",
			"target_username": "alice@example.test",
			"target_password": "secret",
			"selected_paths": [""],
			"target_root": "/Restored"
		}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		assertAPIResponseError(t, rec, http.StatusBadRequest, ErrProviderUnsupported, "mail target for file backup")
	})
}
