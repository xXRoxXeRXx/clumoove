package backup

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/oauth"
)

// replacedCredentialsStore holds a job whose credentials are entered again while
// a run refreshes the old ones.
type replacedCredentialsStore struct {
	stubStore
	job         db.BackupJob
	replacement db.BackupJob
}

func (s *replacedCredentialsStore) GetBackupJobForOwnerContext(context.Context, string, string) (*db.BackupJob, error) {
	job := s.job
	return &job, nil
}

func (s *replacedCredentialsStore) BackupJobTokenSink(string, string) db.OAuthTokenSink { return s }

func (s *replacedCredentialsStore) Persist(context.Context, db.EncryptedOAuthTokens, string) error {
	s.job = s.replacement
	return db.ErrOAuthTokenConflict
}

func TestBackupContinuesWithATokenReplacedDuringTheRefresh(t *testing.T) {
	encrypt := func(value, domain string) string {
		encrypted, err := crypto.EncryptWithDomain(value, credentialsTestKey, domain)
		if err != nil {
			t.Fatal(err)
		}
		return encrypted
	}
	job := func(name string, expiresAt time.Time) db.BackupJob {
		return db.BackupJob{
			ID: "job-1", UserID: "user-1", SourceProvider: "webdav", TargetProvider: "google", TargetUsername: name,
			TargetPasswordEncrypted:     encrypt(name+"-access", crypto.DomainOAuthAccessToken),
			TargetRefreshTokenEncrypted: sql.NullString{String: encrypt(name+"-refresh", crypto.DomainOAuthRefreshToken), Valid: true},
			TargetTokenExpiresAt:        sql.NullTime{Time: expiresAt, Valid: true},
		}
	}
	old, replacement := job("old", time.Now().Add(-time.Minute)), job("new", time.Now().Add(time.Hour))
	c := &Coordinator{
		store:         &replacedCredentialsStore{job: old, replacement: replacement},
		encryptionKey: credentialsTestKey,
		oauthRefresher: oauth.NewRefresher(oauth.RefresherConfig{
			EncryptionKey: credentialsTestKey,
			Refresh: func(context.Context, string, string) (*oauth.TokenResponse, error) {
				return &oauth.TokenResponse{AccessToken: "superseded", RefreshToken: "superseded-refresh", ExpiresIn: 3600}, nil
			},
		}),
	}

	running := old
	if err := c.ensureFreshOAuthToken(context.Background(), &running, "target"); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if running.TargetPasswordEncrypted != replacement.TargetPasswordEncrypted || running.TargetRefreshTokenEncrypted != replacement.TargetRefreshTokenEncrypted {
		t.Error("the run does not use the replaced token")
	}
	if running.TargetUsername != "new" {
		t.Errorf("the replaced token is used with the connection of %q", running.TargetUsername)
	}
}
