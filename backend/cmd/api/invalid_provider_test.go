package main

import (
	"context"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"backend/internal/crypto"
	"backend/internal/db"
)

const invalidProviderTestKey = "01234567890123456789012345678901"

func invalidProviderTestProfiles(t *testing.T) map[string][]driver.Value {
	t.Helper()
	secret, err := crypto.EncryptWithDomain("secret", invalidProviderTestKey, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("encrypt secret: %v", err)
	}
	return map[string][]driver.Value{
		"p-nc": profileTestRow("p-nc", "user-1", "nextcloud", "https://nc.example.test", "alice", secret),
	}
}

func TestMigrationStartRejectsInvalidProvider(t *testing.T) {
	database, state := newMigrationModuleTestDB(t, invalidProviderTestProfiles(t))
	audits := 0
	api := newMigrationAPI(migrationDependencies{
		db:            database,
		encryptionKey: invalidProviderTestKey,
		backgroundCtx: context.Background(),
		rateLimiter:   &scopedRateLimiter{blocked: map[string]bool{}},
		profiles:      &ownedProfileAccess{db: database, encryptionKey: invalidProviderTestKey},
		startIndexer:  func(context.Context, string) { t.Error("indexer started for rejected request") },
		requestEnv: requestEnv{
			writeAudit: func(*http.Request, db.AuditAction, string, string, map[string]interface{}) { audits++ },
		},
	})
	mux := http.NewServeMux()
	api.registerRoutes(mux, headerAuthMiddleware)

	for name, body := range map[string]string{
		"source":                    `{"source_provider":"bogus","source_url":"https://x.example.test","source_password":"k","target_profile_id":"p-nc","paths":["/"]}`,
		"target":                    `{"source_profile_id":"p-nc","target_provider":"bogus","target_url":"https://x.example.test","target_password":"k","paths":["/"]}`,
		"source scheduled":          `{"source_provider":"bogus","source_password":"k","target_profile_id":"p-nc","paths":["/"],"scheduled_time":"2999-01-01T00:00:00Z"}`,
		"target scheduled":          `{"source_profile_id":"p-nc","target_provider":"bogus","target_password":"k","paths":["/"],"scheduled_time":"2999-01-01T00:00:00Z"}`,
		"source credentials in url": `{"source_url":"https://alice:s3cret@x.example.test","target_profile_id":"p-nc","paths":["/"]}`,
		"target credentials in url": `{"source_profile_id":"p-nc","target_url":"https://alice:s3cret@x.example.test","paths":["/"]}`,
		"target contacts":           `{"source_profile_id":"p-nc","target_provider":"bogus","target_password":"k","contacts":["/default"]}`,
	} {
		want := ErrProviderUnsupported
		if strings.HasSuffix(name, "credentials in url") {
			want = ErrURLContainsCredentials
		}
		t.Run(name, func(t *testing.T) {
			rec := performMigrationModuleRequest(mux, http.MethodPost, "/api/migration/start", "user-1", body)
			assertAPIResponseError(t, rec, http.StatusBadRequest, want, name)
			state.mu.Lock()
			defer state.mu.Unlock()
			if len(state.migrations) != 0 || state.schedules != 0 || audits != 0 {
				t.Fatalf("stored migrations=%d schedules=%d audits=%d, want none", len(state.migrations), state.schedules, audits)
			}
		})
	}
}

func TestCreateSyncRejectsInvalidProvider(t *testing.T) {
	database, state := newSyncModuleTestDB(t, invalidProviderTestProfiles(t))
	audits := 0
	api := newSyncAPI(syncDependencies{
		db:            database,
		encryptionKey: invalidProviderTestKey,
		rateLimiter:   &scopedRateLimiter{blocked: map[string]bool{}},
		requestEnv: requestEnv{
			writeAudit: func(*http.Request, db.AuditAction, string, string, map[string]interface{}) { audits++ },
		},
	})
	mux := http.NewServeMux()
	api.registerRoutes(mux, headerAuthMiddleware)

	for name, body := range map[string]string{
		"source":                    `{"source_provider":"bogus","source_url":"https://x.example.test","source_password":"k","target_profile_id":"p-nc","selected_paths":["/"]}`,
		"source credentials in url": `{"source_url":"https://alice:s3cret@x.example.test","target_profile_id":"p-nc","selected_paths":["/"]}`,
		"target credentials in url": `{"source_profile_id":"p-nc","target_url":"https://alice:s3cret@x.example.test","selected_paths":["/"]}`,
		"target":                    `{"source_profile_id":"p-nc","target_provider":"bogus","target_url":"https://x.example.test","target_password":"k","selected_paths":["/"]}`,
	} {
		want := ErrProviderUnsupported
		if strings.HasSuffix(name, "credentials in url") {
			want = ErrURLContainsCredentials
		}
		t.Run(name, func(t *testing.T) {
			rec := performSyncModuleRequest(mux, http.MethodPost, "/api/sync", "user-1", body)
			assertAPIResponseError(t, rec, http.StatusBadRequest, want, name)
			state.mu.Lock()
			defer state.mu.Unlock()
			if len(state.jobs) != 0 || state.schedules != 0 || audits != 0 {
				t.Fatalf("stored jobs=%d schedules=%d audits=%d, want none", len(state.jobs), state.schedules, audits)
			}
		})
	}
}

func TestCreateProfileRejectsCredentialsInURL(t *testing.T) {
	api := newProfileAPI(profileDependencies{
		rateLimiter: allowAllFileRateLimiter{},
		requestEnv:  requestEnv{requireUserID: requireAuthenticatedUserID},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/profiles", strings.NewReader(
		`{"name":"n","provider":"nextcloud","url":"https://alice:s3cret@x.example.test"}`))
	req.Header.Set("X-Test-User", "user-1")
	rec := httptest.NewRecorder()
	headerAuthMiddleware(http.HandlerFunc(api.handleCreateProfile)).ServeHTTP(rec, req)
	assertAPIResponseError(t, rec, http.StatusBadRequest, ErrURLContainsCredentials, "create profile")
}
