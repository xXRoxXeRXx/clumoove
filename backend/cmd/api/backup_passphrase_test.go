package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/db"
)

const (
	testRepositoryID = "11111111-2222-3333-4444-555555555555"
	testPassphrase   = "correct horse battery staple"
	testAPISecret    = "01234567890123456789012345678901"
)

func TestBackupJobResponsesSayWhetherTheJobIsEncryptedWithoutKeyMaterial(t *testing.T) {
	publicKey := []byte("public-key-material-of-the-backup")
	jobs := []db.BackupJob{
		{ID: "v1", FormatVersion: 1, RepositoryID: testRepositoryID},
		{ID: "v2", FormatVersion: 2, RepositoryID: testRepositoryID, EncryptionPublicKey: publicKey},
	}
	api, _ := newFakeBackupAPI(&fakeBackupAPIStore{jobs: jobs, job: &jobs[1]})

	list := serveBackup(t, api, http.MethodGet, "/api/backup", "")
	var got []map[string]any
	if err := json.Unmarshal(list.Body.Bytes(), &got); err != nil || len(got) != 2 {
		t.Fatalf("list = %s (%v)", list.Body.String(), err)
	}
	if got[0]["encrypted"] != false || got[1]["encrypted"] != true {
		t.Errorf("encrypted = %v and %v, want false and true", got[0]["encrypted"], got[1]["encrypted"])
	}

	single := serveBackup(t, api, http.MethodGet, "/api/backup/v2", "")
	if !strings.Contains(single.Body.String(), `"encrypted":true`) {
		t.Errorf("job = %s, want encrypted", single.Body.String())
	}
	encodedKey, _ := json.Marshal(publicKey)
	for _, body := range []string{list.Body.String(), single.Body.String()} {
		for _, secret := range []string{strings.Trim(string(encodedKey), `"`), testRepositoryID, "key", "salt"} {
			if strings.Contains(body, secret) {
				t.Errorf("response contains %q: %s", secret, body)
			}
		}
	}
}

// encryptedPreviewStore holds one ready preview of an encrypted backup that
// belongs to one user.
type encryptedPreviewStore struct {
	db.RestoreAPIStore
	owner    string
	keys     db.RestorePreviewKeys
	keysErr  error
	consumed bool
	dataKeys db.RestoreDataKeys
}

func (s *encryptedPreviewStore) GetRestorePreviewKeysContext(_ context.Context, previewID, userID string) (*db.RestorePreviewKeys, error) {
	if s.keysErr != nil {
		return nil, s.keysErr
	}
	if previewID != "p1" || userID != s.owner {
		return nil, db.ErrRestorePreviewNotFound
	}
	if s.consumed {
		return nil, db.ErrRestorePreviewInvalidState
	}
	return &s.keys, nil
}

func (s *encryptedPreviewStore) ConsumeRestorePreviewContext(_ context.Context, _, _ string, dataKeys db.RestoreDataKeys) (*db.RestoreJob, *db.RestoreRun, error) {
	s.consumed, s.dataKeys = true, dataKeys
	return &db.RestoreJob{ID: "job-1"}, &db.RestoreRun{ID: "run-1"}, nil
}

// limiterCall is one question to the rate limiter.
type limiterCall struct {
	scope, key string
}

type recordingRateLimiter struct {
	blocked string
	calls   []limiterCall
}

func (l *recordingRateLimiter) Allow(_ context.Context, scope, key string, _ int, _ time.Duration) bool {
	l.calls = append(l.calls, limiterCall{scope, key})
	return scope != l.blocked
}

type passphraseTest struct {
	t       *testing.T
	api     *backupAPI
	store   *encryptedPreviewStore
	limiter *recordingRateLimiter
	// seen collects everything that is logged or audited.
	seen strings.Builder
}

func newPassphraseTest(t *testing.T) *passphraseTest {
	t.Helper()
	pair, err := backuprepo.GenerateKeyPair(testRepositoryID, []byte(testPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	key, wrapped, err := backuprepo.NewDataKey(testRepositoryID, pair.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	p := &passphraseTest{t: t, limiter: &recordingRateLimiter{}, store: &encryptedPreviewStore{owner: "user-1", keys: db.RestorePreviewKeys{
		FormatVersion: 2, RepositoryID: testRepositoryID, KeyPair: pair, WrappedDataKeys: map[string][]byte{key.ID(): wrapped},
	}}}
	log := func(_ *http.Request, format string, args ...any) { fmt.Fprintf(&p.seen, format+"\n", args...) }
	p.api = newBackupAPI(backupDependencies{
		backups:        &fakeBackupAPIStore{},
		restores:       p.store,
		encryptionKey:  testAPISecret,
		rateLimiter:    p.limiter,
		keyDerivations: backuprepo.NewDerivationLimiter(1, 0),
		requestEnv: requestEnv{
			logf: log, infof: log, warnf: log,
			requireUserID: func(http.ResponseWriter, *http.Request) (string, bool) { return "user-1", true },
			writeAudit: func(_ *http.Request, action db.AuditAction, target, actor string, details map[string]interface{}) {
				fmt.Fprintf(&p.seen, "%v %s %s %v\n", action, target, actor, details)
			},
		},
	})
	return p
}

func passphraseBody(passphrase string) string {
	body, _ := json.Marshal(map[string]string{"passphrase": passphrase})
	return string(body)
}

func (p *passphraseTest) refused(body string, status int, code APIErrorCode) {
	p.t.Helper()
	assertAPIError(p.t, serveBackup(p.t, p.api, http.MethodPost, "/api/restore/previews/p1/consume", body), status, code)
	if p.store.consumed {
		p.t.Fatal("a refused attempt used up the preview")
	}
}

func (p *passphraseTest) accepted(body string) {
	p.t.Helper()
	rec := serveBackup(p.t, p.api, http.MethodPost, "/api/restore/previews/p1/consume", body)
	if rec.Code != http.StatusAccepted {
		p.t.Fatalf("start = %d %s, want 202", rec.Code, rec.Body.String())
	}
	if !p.store.consumed || len(p.store.dataKeys) != len(p.store.keys.WrappedDataKeys) {
		p.t.Fatalf("run started with %d data keys, want %d", len(p.store.dataKeys), len(p.store.keys.WrappedDataKeys))
	}
	if strings.Contains(rec.Body.String(), "battery") {
		p.t.Errorf("response contains the passphrase: %s", rec.Body.String())
	}
}

func TestStartingAnEncryptedRestoreAsksForThePassphrase(t *testing.T) {
	const wrong = "incorrect horse battery staple"
	p := newPassphraseTest(t)
	p.refused("", http.StatusBadRequest, ErrBackupPassphraseRequired)
	p.refused(`{}`, http.StatusBadRequest, ErrBackupPassphraseRequired)
	p.refused(passphraseBody(""), http.StatusBadRequest, ErrBackupPassphraseRequired)
	p.refused(passphraseBody(wrong), http.StatusBadRequest, ErrBackupPassphraseWrong)
	p.refused(`{"passphrase":17}`, http.StatusBadRequest, ErrInvalidBody)
	p.accepted(passphraseBody(testPassphrase))

	if seen := p.seen.String(); strings.Contains(seen, "battery") {
		t.Errorf("logs or audit entries contain a passphrase: %s", seen)
	}
}

func TestStartingAnEncryptedRestoreIsLimitedToTheOwner(t *testing.T) {
	p := newPassphraseTest(t)
	p.store.owner = "user-2"
	for _, body := range []string{"", passphraseBody(testPassphrase)} {
		foreign := serveBackup(t, p.api, http.MethodPost, "/api/restore/previews/p1/consume", body)
		missing := serveBackup(t, p.api, http.MethodPost, "/api/restore/previews/unknown/consume", body)
		assertAPIError(t, foreign, http.StatusNotFound, ErrRestoreNotFound)
		if foreign.Code != missing.Code || foreign.Body.String() != missing.Body.String() {
			t.Errorf("foreign = %d %s, missing = %d %s, want the same", foreign.Code, foreign.Body, missing.Code, missing.Body)
		}
	}
	if p.store.consumed {
		t.Error("another user started the restore")
	}
}

func TestPassphraseAttemptsAreRateLimitedPerUser(t *testing.T) {
	p := newPassphraseTest(t)
	p.limiter.blocked = "backup-passphrase"
	p.refused(passphraseBody(testPassphrase), http.StatusTooManyRequests, ErrRateLimited)
	if last := p.limiter.calls[len(p.limiter.calls)-1]; last != (limiterCall{"backup-passphrase", "user-1"}) {
		t.Errorf("limiter was asked for %+v, want the user's passphrase attempts", last)
	}
	p.limiter.blocked = ""
	p.accepted(passphraseBody(testPassphrase))
}

func TestSimultaneousKeyDerivationsAreBounded(t *testing.T) {
	p := newPassphraseTest(t)
	release, err := p.api.keyDerivations.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p.refused(passphraseBody(testPassphrase), http.StatusServiceUnavailable, ErrBackupPassphraseBusy)
	release()
	p.accepted(passphraseBody(testPassphrase))

	// The limit has to hold for the whole process, not for one module instance.
	first, second := newBackupAPI(backupDependencies{}), newBackupAPI(backupDependencies{})
	if first.keyDerivations == nil || first.keyDerivations != second.keyDerivations {
		t.Error("two backup modules do not share one derivation limit")
	}
}

func TestUnusableBackupKeysHaveTheirOwnErrors(t *testing.T) {
	p := newPassphraseTest(t)
	salt := p.store.keys.KeyPair.Private.Salt
	p.store.keys.KeyPair.Private.Salt = nil
	p.refused(passphraseBody(testPassphrase), http.StatusConflict, ErrBackupKeyInvalid)
	p.store.keys.KeyPair.Private.Salt = salt

	p.store.keys.FormatVersion = 3
	p.refused(passphraseBody(testPassphrase), http.StatusConflict, ErrBackupFormatUnsupported)
}

func TestStartingAnUnencryptedRestoreNeedsNoPassphrase(t *testing.T) {
	for _, body := range []string{"", `{}`} {
		p := newPassphraseTest(t)
		p.store.keys = db.RestorePreviewKeys{FormatVersion: 1, RepositoryID: testRepositoryID}
		p.limiter.blocked = "backup-passphrase"
		p.accepted(body)
		if p.store.dataKeys != nil {
			t.Error("an unencrypted restore got data keys")
		}
	}
}

func TestPreviewErrorsKeepTheirCodesForEncryptedBackups(t *testing.T) {
	p := newPassphraseTest(t)
	p.store.keysErr = db.ErrRestorePreviewExpired
	p.refused(passphraseBody(testPassphrase), http.StatusConflict, ErrRestorePreviewExpired)
	p.store.keysErr = errors.New("connection lost")
	p.refused(passphraseBody(testPassphrase), http.StatusConflict, ErrRestorePreviewInvalidState)
}
