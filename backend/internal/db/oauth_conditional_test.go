package db

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

func TestErrOAuthTokenConflictSentinel(t *testing.T) {
	if ErrOAuthTokenConflict == nil {
		t.Fatal("ErrOAuthTokenConflict sentinel error is nil")
	}
	if ErrOAuthTokenConflict.Error() != "oauth token update conflict: persisted token changed concurrently" {
		t.Errorf("unexpected error string: %v", ErrOAuthTokenConflict)
	}
}

// A migration must retain OAuth credentials from creation through the worker's
// getMigration lookup. The worker refreshes after that lookup, so dropping
// either set of columns makes every OAuth provider fail at its first 401.
func TestCreateMigrationPersistsOAuthTokens(t *testing.T) {
	database := newTestDatabaseWithUser(t)

	expiresAt := time.Now().Add(time.Hour).Truncate(time.Second)
	migration := &Migration{
		UserID:                      sql.NullString{String: testUserUUID, Valid: true},
		SourceURL:                   "oauth://onedrive",
		SourceUsername:              "source-user",
		SourcePasswordEncrypted:     "source-access",
		SourceProvider:              "onedrive",
		SourceRefreshTokenEncrypted: sql.NullString{String: "source-refresh", Valid: true},
		SourceTokenExpiresAt:        sql.NullTime{Time: expiresAt, Valid: true},
		TargetURL:                   "https://target.example",
		TargetUsername:              "target-user",
		TargetPasswordEncrypted:     "target-access",
		TargetProvider:              "google",
		TargetRefreshTokenEncrypted: sql.NullString{String: "target-refresh", Valid: true},
		TargetTokenExpiresAt:        sql.NullTime{Time: expiresAt, Valid: true},
		Status:                      "INDEXING",
		ConflictStrategy:            "SKIP",
		TargetDir:                   "/",
		Threads:                     1,
	}
	if _, err := createMigration(database, migration); err != nil {
		t.Fatalf("create migration: %v", err)
	}

	stored, err := getMigration(database, migration.ID)
	if err != nil {
		t.Fatalf("get migration: %v", err)
	}
	if !stored.SourceRefreshTokenEncrypted.Valid || stored.SourceRefreshTokenEncrypted.String != "source-refresh" ||
		!stored.TargetRefreshTokenEncrypted.Valid || stored.TargetRefreshTokenEncrypted.String != "target-refresh" {
		t.Fatalf("OAuth refresh tokens were not retained: source=%+v target=%+v", stored.SourceRefreshTokenEncrypted, stored.TargetRefreshTokenEncrypted)
	}
	if !stored.SourceTokenExpiresAt.Valid || !stored.TargetTokenExpiresAt.Valid {
		t.Fatalf("OAuth token expiry was not retained: source=%+v target=%+v", stored.SourceTokenExpiresAt, stored.TargetTokenExpiresAt)
	}
}

func TestConditionalOAuthTokenUpdate(t *testing.T) {
	database := newTestDatabaseWithUser(t)

	now := time.Now().Truncate(time.Second)

	// Seed sync job
	_, err := database.Exec(`
		INSERT INTO fixture.sync_jobs (id, status, source_provider, target_provider, source_password_encrypted, source_refresh_token_encrypted, source_token_expires_at)
		VALUES (md5('sync-1')::uuid, 'RUNNING', 'google', 'nextcloud', 'old-pass', 'old-refresh', $1)
	`, now.Add(1*time.Hour))
	if err != nil {
		t.Fatalf("seed sync job: %v", err)
	}

	// 1. Updating with matching expected refresh token should succeed and overwrite tokens
	laterExp := now.Add(2 * time.Hour)
	err = newSyncJobTokenSink(database, testID("sync-1"), "source").Persist(context.Background(), EncryptedOAuthTokens{Access: "new-pass-1", Refresh: "new-refresh-1", ExpiresAt: laterExp}, "old-refresh")
	if err != nil {
		t.Fatalf("sync job token sink Persist failed: %v", err)
	}

	var curPass, curRefresh string
	var curExp time.Time
	err = database.QueryRow(`SELECT source_password_encrypted, source_refresh_token_encrypted, source_token_expires_at FROM sync_jobs WHERE id = md5('sync-1')::uuid`).Scan(&curPass, &curRefresh, &curExp)
	if err != nil {
		t.Fatalf("query sync job: %v", err)
	}

	if curPass != "new-pass-1" || curRefresh != "new-refresh-1" {
		t.Errorf("expected new-pass-1 / new-refresh-1, got pass=%q refresh=%q", curPass, curRefresh)
	}

	// 2. Updating with mismatched expected refresh token (concurrent update occurred) must return ErrOAuthTokenConflict
	earlierExp := now.Add(30 * time.Minute)
	err = newSyncJobTokenSink(database, testID("sync-1"), "source").Persist(context.Background(), EncryptedOAuthTokens{Access: "stale-pass", Refresh: "stale-refresh", ExpiresAt: earlierExp}, "stale-old-token")
	if err == nil {
		t.Fatalf("expected ErrOAuthTokenConflict when expectedRefreshTokenEncrypted mismatches, got nil")
	}
	if err != ErrOAuthTokenConflict {
		t.Fatalf("expected ErrOAuthTokenConflict, got %v", err)
	}

	// Ensure DB row was NOT modified by the mismatched call
	err = database.QueryRow(`SELECT source_password_encrypted, source_refresh_token_encrypted FROM sync_jobs WHERE id = md5('sync-1')::uuid`).Scan(&curPass, &curRefresh)
	if err != nil {
		t.Fatalf("query sync job after stale: %v", err)
	}

	if curPass != "new-pass-1" || curRefresh != "new-refresh-1" {
		t.Errorf("CAS failed: mismatched token update overwrote DB tokens")
	}
}

func TestConditionalConnectionProfileOAuthTokenUpdate(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	now := time.Now().Truncate(time.Second)
	if _, err := database.Exec(`
		INSERT INTO fixture.connection_profiles (id, password_encrypted, refresh_token_encrypted, token_expires_at)
		VALUES (md5('onedrive-profile')::uuid, 'old-access', 'old-refresh', $1)
	`, now); err != nil {
		t.Fatal(err)
	}

	expiresAt := now.Add(time.Hour)
	if err := newConnectionProfileTokenSink(database, testID("onedrive-profile")).Persist(context.Background(), EncryptedOAuthTokens{Access: "new-access", Refresh: "new-refresh", ExpiresAt: expiresAt}, "old-refresh"); err != nil {
		t.Fatal(err)
	}
	var access, refresh string
	if err := database.QueryRow(`SELECT password_encrypted, refresh_token_encrypted FROM connection_profiles WHERE id = md5('onedrive-profile')::uuid`).Scan(&access, &refresh); err != nil {
		t.Fatal(err)
	}
	if access != "new-access" || refresh != "new-refresh" {
		t.Fatalf("persisted tokens = %q, %q; want new values", access, refresh)
	}
	if err := newConnectionProfileTokenSink(database, testID("onedrive-profile")).Persist(context.Background(), EncryptedOAuthTokens{Access: "stale-access", Refresh: "stale-refresh", ExpiresAt: expiresAt}, "old-refresh"); err != ErrOAuthTokenConflict {
		t.Fatalf("stale update error = %v, want ErrOAuthTokenConflict", err)
	}
}

func TestGetExpiringOAuthSyncJobs(t *testing.T) {
	database := newTestDatabaseWithUser(t)

	now := time.Now()

	// Seed one expiring sync job (expires in 5 minutes) and one non-expiring sync job (expires in 2 hours)
	_, err := database.Exec(`
		INSERT INTO fixture.sync_jobs (id, status, source_provider, target_provider, source_refresh_token_encrypted, source_token_expires_at)
		VALUES
		  (md5('expiring-sync')::uuid, 'RUNNING', 'google', 'nextcloud', 'refresh-token-1', $1),
		  (md5('fresh-sync')::uuid, 'RUNNING', 'dropbox', 'nextcloud', 'refresh-token-2', $2)
	`, now.Add(5*time.Minute), now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("seed sync jobs: %v", err)
	}

	expiring, err := getExpiringOAuthSyncJobs(database)
	if err != nil {
		t.Fatalf("getExpiringOAuthSyncJobs failed: %v", err)
	}

	if len(expiring) != 1 {
		t.Fatalf("expected 1 expiring sync job, got %d", len(expiring))
	}

	if expiring[0].SyncJobID != testID("expiring-sync") || expiring[0].Role != "source" || expiring[0].Provider != "google" {
		t.Errorf("unexpected expiring entry: %+v", expiring[0])
	}
}
