package restore

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/oauth"
)

const oauthTestKey = "01234567890123456789012345678901"

// tokenStore records through which sink a rotated token was stored.
type tokenStore struct {
	stubStore
	token     oauth.StoredToken
	persisted map[string]string
}

func (s *tokenStore) GetRestoreRunCredentialSnapshotContext(context.Context, string) (string, sql.NullString, sql.NullTime, error) {
	return s.token.Access, s.token.Refresh, s.token.ExpiresAt, nil
}
func (s *tokenStore) GetBackupRepositoryConnectionContext(context.Context, string) (*db.BackupRepositoryConnection, error) {
	return &db.BackupRepositoryConnection{PasswordEncrypted: s.token.Access, RefreshTokenEncrypted: s.token.Refresh, TokenExpiresAt: s.token.ExpiresAt}, nil
}
func (s *tokenStore) RestoreRunTokenSink(id string) db.OAuthTokenSink {
	return tokenSink{s, "run " + id}
}
func (s *tokenStore) BackupRepositoryTokenSink(id string) db.OAuthTokenSink {
	return tokenSink{s, "repository " + id}
}

type tokenSink struct {
	store *tokenStore
	owner string
}

func (s tokenSink) Persist(_ context.Context, rotated db.EncryptedOAuthTokens, _ string) error {
	s.store.persisted[s.owner] = rotated.Access
	return nil
}

func TestRestoreRefreshesTargetAndRepositoryTokens(t *testing.T) {
	encrypt := func(value, domain string) string {
		encrypted, err := crypto.EncryptWithDomain(value, oauthTestKey, domain)
		if err != nil {
			t.Fatal(err)
		}
		return encrypted
	}
	expired := oauth.StoredToken{
		Access:    encrypt("old", crypto.DomainOAuthAccessToken),
		Refresh:   sql.NullString{String: encrypt("refresh", crypto.DomainOAuthRefreshToken), Valid: true},
		ExpiresAt: sql.NullTime{Time: time.Now().Add(-time.Minute), Valid: true},
	}
	store := &tokenStore{token: expired, persisted: map[string]string{}}
	c := &Coordinator{store: store, encryptionKey: oauthTestKey, oauthRefresher: oauth.NewRefresher(oauth.RefresherConfig{
		EncryptionKey: oauthTestKey,
		Refresh: func(context.Context, string, string) (*oauth.TokenResponse, error) {
			return &oauth.TokenResponse{AccessToken: "new", RefreshToken: "refresh", ExpiresIn: 3600}, nil
		},
	})}

	target, err := c.ensureFreshRestoreTargetOAuthToken(context.Background(), "user-1", "1", "google", "", expired)
	if err != nil || target == "" || target != store.persisted["run 1"] {
		t.Errorf("target token = %q, %v; persisted %v", target, err, store.persisted)
	}
	repository, err := c.ensureFreshRepositoryOAuthToken(context.Background(), &db.BackupRepositoryConnection{
		BackupJobID: "2", UserID: "user-1", Provider: "google",
		PasswordEncrypted: expired.Access, RefreshTokenEncrypted: expired.Refresh, TokenExpiresAt: expired.ExpiresAt,
	})
	if err != nil || repository == "" || repository != store.persisted["repository 2"] {
		t.Errorf("repository token = %q, %v; persisted %v", repository, err, store.persisted)
	}
}
