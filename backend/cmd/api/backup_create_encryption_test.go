package main

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/crypto"
	"backend/internal/db"
)

// createdJobStore keeps the job that was created.
type createdJobStore struct {
	db.BackupAPIStore
	created *db.CreateBackupJobParams
}

func (s *createdJobStore) CreateBackupJobContext(_ context.Context, p db.CreateBackupJobParams) (string, error) {
	s.created = &p
	return "job-1", nil
}

type creationTest struct {
	t       *testing.T
	api     *backupAPI
	store   *createdJobStore
	limiter *scopedRateLimiter
	// seen collects everything that is logged or audited.
	seen strings.Builder
}

func newCreationTest(t *testing.T) *creationTest {
	t.Helper()
	secret, err := crypto.EncryptWithDomain("saved-secret", testAPISecret, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatal(err)
	}
	oauthAccess, err := crypto.EncryptWithDomain("oauth-access", testAPISecret, crypto.DomainOAuthAccessToken)
	if err != nil {
		t.Fatal(err)
	}
	oauthRefresh, err := crypto.EncryptWithDomain("oauth-refresh", testAPISecret, crypto.DomainOAuthRefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	oauthWithRefresh := profileTestRow("p-oauth", "user-1", "google", "", "alice@example.test", oauthAccess)
	oauthWithRefresh[7] = oauthRefresh
	oauthWithRefresh[8] = time.Now().UTC().Add(time.Hour)
	oauthNoRefresh := profileTestRow("p-oauth-no-refresh", "user-1", "google", "", "bob@example.test", oauthAccess)
	oauthNoRefresh[8] = time.Now().UTC().Add(time.Hour)

	profiles, _ := newBackupModuleTestDB(t, map[string][]driver.Value{
		"p-src":              profileTestRow("p-src", "user-1", "nextcloud", "https://src.example.test", "alice", secret),
		"p-imap":             profileTestRow("p-imap", "user-1", "imap", "imaps://mail.example.test:993", "alice@example.test", secret),
		"p-tgt":              profileTestRow("p-tgt", "user-1", "webdav", "https://tgt.example.test", "bob", secret),
		"p-other":            profileTestRow("p-other", "user-2", "webdav", "https://other.example.test", "mallory", secret),
		"p-oauth":            oauthWithRefresh,
		"p-oauth-no-refresh": oauthNoRefresh,
	})
	c := &creationTest{t: t, store: &createdJobStore{}, limiter: &scopedRateLimiter{blocked: map[string]bool{}}}
	log := func(_ *http.Request, format string, args ...any) { fmt.Fprintf(&c.seen, format+"\n", args...) }
	c.api = newBackupAPI(backupDependencies{
		db:             profiles,
		backups:        c.store,
		encryptionKey:  testAPISecret,
		rateLimiter:    c.limiter,
		keyDerivations: backuprepo.NewDerivationLimiter(1, 0),
		requestEnv: requestEnv{
			logf: log, infof: log, warnf: log,
			requireUserID: func(http.ResponseWriter, *http.Request) (string, bool) { return "user-1", true },
			writeAudit: func(_ *http.Request, action db.AuditAction, target, actor string, details map[string]interface{}) {
				fmt.Fprintf(&c.seen, "%v %s %s %v\n", action, target, actor, details)
			},
		},
	})
	return c
}

// create requests an otherwise valid job with the given additional fields.
func (c *creationTest) create(fields map[string]any) *httptest.ResponseRecorder {
	c.t.Helper()
	request := map[string]any{
		"source_profile_id": "p-src", "target_profile_id": "p-tgt", "selected_paths": []string{"/Docs"}, "target_dir": "/Backups",
		"cron_expression": "0 0 * * *", "timezone": "UTC", "retention_count": 7, "threads": 2,
	}
	maps.Copy(request, fields)
	body, err := json.Marshal(request)
	if err != nil {
		c.t.Fatal(err)
	}
	c.store.created = nil
	return serveBackup(c.t, c.api, http.MethodPost, "/api/backup", string(body))
}

func (c *creationTest) refused(fields map[string]any, status int, code APIErrorCode) {
	c.t.Helper()
	assertAPIError(c.t, c.create(fields), status, code)
	if c.store.created != nil {
		c.t.Errorf("a job was created although the request was refused with %s", code)
	}
}

func TestCreatingABackupWithAPassphraseEncryptsIt(t *testing.T) {
	c := newCreationTest(t)
	rec := c.create(map[string]any{"passphrase": testPassphrase, "passphrase_loss_acknowledged": true})
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"id":"job-1"}` {
		t.Fatalf("create = %d %s, want only the job ID", rec.Code, rec.Body)
	}
	job := c.store.created
	if job.KeyPair == nil {
		t.Fatal("the job has no keys")
	}
	private, err := job.KeyPair.Unlock(job.RepositoryID, []byte(testPassphrase))
	if err != nil {
		t.Fatalf("the passphrase does not open the job's key: %v", err)
	}
	private.Destroy()
	if seen := c.seen.String(); strings.Contains(seen, "battery") {
		t.Errorf("logs or audit entries contain the passphrase: %s", seen)
	}

	first := job.RepositoryID
	c.create(map[string]any{"passphrase": testPassphrase, "passphrase_loss_acknowledged": true})
	if c.store.created.RepositoryID == first {
		t.Error("two jobs share a repository ID")
	}
}

func TestCreatingABackupWithTheOptOutLeavesItUnencrypted(t *testing.T) {
	c := newCreationTest(t)
	if rec := c.create(map[string]any{"unencrypted": true}); rec.Code != http.StatusOK {
		t.Fatalf("create = %d %s, want 200", rec.Code, rec.Body)
	}
	if c.store.created.KeyPair != nil || c.store.created.RepositoryID == "" {
		t.Errorf("job = repository %q with keys %v, want an ID and no keys", c.store.created.RepositoryID, c.store.created.KeyPair != nil)
	}
}

func TestCreatingABackupNeedsAClearEncryptionChoice(t *testing.T) {
	c := newCreationTest(t)
	for name, test := range map[string]struct {
		fields map[string]any
		code   APIErrorCode
	}{
		"neither, as older clients send it": {nil, ErrBackupPassphraseRequired},
		"opt-out set to false":              {map[string]any{"unencrypted": false}, ErrBackupPassphraseRequired},
		"acknowledgement alone":             {map[string]any{"passphrase_loss_acknowledged": true}, ErrBackupPassphraseRequired},
		"empty passphrase":                  {map[string]any{"passphrase": "", "passphrase_loss_acknowledged": true}, ErrBackupPassphraseRequired},
		"null passphrase":                   {map[string]any{"passphrase": nil, "passphrase_loss_acknowledged": true}, ErrBackupPassphraseRequired},
		"11 characters":                     {map[string]any{"passphrase": "elevenchars", "passphrase_loss_acknowledged": true}, ErrBackupPassphraseTooShort},
		"no acknowledgement":                {map[string]any{"passphrase": testPassphrase}, ErrBackupPassphraseLossNotAcknowledged},
		"acknowledgement set to false":      {map[string]any{"passphrase": testPassphrase, "passphrase_loss_acknowledged": false}, ErrBackupPassphraseLossNotAcknowledged},
		"opt-out with passphrase":           {map[string]any{"unencrypted": true, "passphrase": testPassphrase, "passphrase_loss_acknowledged": true}, ErrBackupEncryptionChoiceInvalid},
		"opt-out with acknowledgement":      {map[string]any{"unencrypted": true, "passphrase_loss_acknowledged": true}, ErrBackupEncryptionChoiceInvalid},
		"passphrase of another type":        {map[string]any{"passphrase": 123456789012, "passphrase_loss_acknowledged": true}, ErrInvalidBody},
	} {
		t.Run(name, func(t *testing.T) {
			c.t = t
			c.refused(test.fields, http.StatusBadRequest, test.code)
		})
	}
	if seen := c.seen.String(); strings.Contains(seen, "battery") || strings.Contains(seen, "elevenchars") {
		t.Errorf("logs or audit entries contain a passphrase: %s", seen)
	}
}

func TestCreatingABackupDerivesNoKeyForAnInvalidRequest(t *testing.T) {
	c := newCreationTest(t)
	release, err := c.api.keyDerivations.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	encrypted := func(field string, value any) map[string]any {
		return map[string]any{"passphrase": testPassphrase, "passphrase_loss_acknowledged": true, field: value}
	}
	// With every slot taken, any attempt to derive a key would answer 503.
	c.refused(encrypted("target_profile_id", "p-other"), http.StatusNotFound, ErrProfileNotFound)
	c.refused(encrypted("source_profile_id", "p-oauth-no-refresh"), http.StatusBadRequest, ErrRefreshTokenMissing)
	c.refused(encrypted("target_profile_id", "p-oauth-no-refresh"), http.StatusBadRequest, ErrRefreshTokenMissing)
	c.refused(encrypted("cron_expression", "invalid"), http.StatusBadRequest, ErrBackupCronInvalid)
	c.refused(encrypted("threads", 17), http.StatusBadRequest, ErrThreadsOutOfRange)
	c.limiter.blocked["migration-sync-mutation"] = true
	c.refused(encrypted("threads", 2), http.StatusTooManyRequests, ErrRateLimited)
	c.limiter.blocked["migration-sync-mutation"] = false
	c.refused(encrypted("threads", 2), http.StatusServiceUnavailable, ErrBackupPassphraseBusy)
	if rec := c.create(map[string]any{"unencrypted": true}); rec.Code != http.StatusOK {
		t.Errorf("an unencrypted job waited for a key derivation: %d %s", rec.Code, rec.Body)
	}
	release()
	for range 2 {
		if rec := c.create(encrypted("threads", 2)); rec.Code != http.StatusOK {
			t.Errorf("create with a free slot = %d %s, want 200", rec.Code, rec.Body)
		}
	}
}

func TestCreatingABackupRequiresOAuthRefreshToken(t *testing.T) {
	c := newCreationTest(t)

	c.refused(map[string]any{
		"source_profile_id": "p-oauth-no-refresh",
		"unencrypted":       true,
	}, http.StatusBadRequest, ErrRefreshTokenMissing)

	c.refused(map[string]any{
		"target_profile_id": "p-oauth-no-refresh",
		"unencrypted":       true,
	}, http.StatusBadRequest, ErrRefreshTokenMissing)

	if rec := c.create(map[string]any{
		"source_profile_id": "p-oauth",
		"unencrypted":       true,
	}); rec.Code != http.StatusOK {
		t.Fatalf("create with oauth source refresh token = %d %s, want 200", rec.Code, rec.Body)
	}

	if rec := c.create(map[string]any{
		"target_profile_id": "p-oauth",
		"unencrypted":       true,
	}); rec.Code != http.StatusOK {
		t.Fatalf("create with oauth target refresh token = %d %s, want 200", rec.Code, rec.Body)
	}
}
