package main

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/oauth"
)

// A user can cancel a migration while the daemon is still refreshing its
// token. A late refresh failure must not overwrite that decision.
func TestRotationDaemonFailMigrationDoesNotOverwriteTerminalOrCancelled(t *testing.T) {
	for _, tc := range []struct {
		from, want string
	}{
		{"RUNNING", "FAILED"},
		{"INDEXING", "FAILED"},
		{"CANCELLED", "CANCELLED"},
		{"COMPLETED", "COMPLETED"},
		{"COMPLETED_WITH_ERRORS", "COMPLETED_WITH_ERRORS"},
		{"FAILED", "FAILED"},
	} {
		t.Run(tc.from, func(t *testing.T) {
			database, state := newMigrationModuleTestDB(t, nil)
			now := time.Now().UTC()
			state.setMigration(&migrationModuleRecord{id: "m-1", userID: "user-1", status: tc.from, createdAt: now, updatedAt: now})
			d := &oauthRotationDaemon{db: database, migrations: storeFor(database, db.NewMigrationStore), syncs: storeFor(database, db.NewSyncStore)}

			d.failMigrationAfterRefreshFailure(context.Background(), "m-1", "dropbox")

			if got := state.getStatus("m-1"); got != tc.want {
				t.Fatalf("status = %q, want %q", got, tc.want)
			}
		})
	}
}

// Within the daemon's 5-minute margin a rotation starts, which re-reads the job
// under the token lock. Outside it, or for a job that ended, nothing happens.
func TestRotationDaemonRotatesActiveJobsWithinItsMargin(t *testing.T) {
	const key = "01234567890123456789012345678901"
	refreshEnc, err := crypto.EncryptWithDomain("refresh", key, crypto.DomainOAuthRefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		lifetime    time.Duration
		activeUntil int // number of loads that still see an active job
		wantLoads   int
	}{
		"within the margin":     {lifetime: 4 * time.Minute, activeUntil: 9, wantLoads: 2},
		"renewed by a worker":   {lifetime: 6 * time.Minute, activeUntil: 9, wantLoads: 1},
		"already ended":         {lifetime: time.Minute, activeUntil: 0, wantLoads: 1},
		"ended before the lock": {lifetime: time.Minute, activeUntil: 1, wantLoads: 2},
	} {
		t.Run(name, func(t *testing.T) {
			loads := 0
			d := &oauthRotationDaemon{encryptionKey: key}
			// No OAuth credentials are configured, so a refresh that is attempted
			// fails without being a rejection of the token.
			d.rotateExpiringOAuthJob(context.Background(), oauthRotationLogger(context.Background()), expiringOAuthJobSpec{
				jobType: "migration", jobID: "m-" + name, role: "source", provider: "google",
				load: func(context.Context) (rotationSnapshot, error) {
					loads++
					return rotationSnapshot{userID: "user-1", active: loads <= tc.activeUntil, token: oauth.StoredToken{
						Access:    "access",
						Refresh:   sql.NullString{String: refreshEnc, Valid: true},
						ExpiresAt: sql.NullTime{Time: time.Now().Add(tc.lifetime), Valid: true},
					}}, nil
				},
				markFailed: func() { t.Error("the job was marked as failed") },
			})
			if loads != tc.wantLoads {
				t.Errorf("the job was read %d times, want %d", loads, tc.wantLoads)
			}
		})
	}
}
