package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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
	owner   string
	keys    db.BackupKeys
	keysErr error
	// previewErr fails only the lookup of the preview itself.
	previewErr error
	consumed   bool
	dataKeys   db.RestoreDataKeys
}

func (s *encryptedPreviewStore) GetRestorePreviewKeysContext(_ context.Context, previewID, userID string) (*db.BackupKeys, error) {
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

func (s *encryptedPreviewStore) GetRestorePreviewForOwnerContext(_ context.Context, previewID, userID string) (*db.RestorePreview, error) {
	if s.previewErr != nil {
		return nil, s.previewErr
	}
	return &db.RestorePreview{ID: previewID, UserID: userID, BackupJobID: "b1"}, nil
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
	p := &passphraseTest{t: t, limiter: &recordingRateLimiter{}, store: &encryptedPreviewStore{owner: "user-1", keys: db.BackupKeys{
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
		p.store.keys = db.BackupKeys{FormatVersion: 1, RepositoryID: testRepositoryID}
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

// encryptedJobStore holds one encrypted job that belongs to one user.
type encryptedJobStore struct {
	db.BackupAPIStore
	owner    string
	inactive bool
	keys     db.BackupKeys
	loadErr  error
	saveErr  error
	// beforeSave runs between loading and storing keys.
	beforeSave func()
	saved      int
}

func (s *encryptedJobStore) VerifyBackupJobOwnershipContext(_ context.Context, jobID, userID string) (bool, error) {
	return jobID == "b1" && userID == s.owner, nil
}

func (s *encryptedJobStore) GetBackupKeysContext(_ context.Context, jobID, userID string) (*db.BackupKeys, error) {
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	if jobID != "b1" || userID != s.owner || s.inactive {
		return nil, sql.ErrNoRows
	}
	keys := s.keys
	return &keys, nil
}

func (s *encryptedJobStore) ReplaceBackupPrivateKeyContext(_ context.Context, jobID, userID string, current, replacement backuprepo.ProtectedKey) (bool, error) {
	if s.beforeSave != nil {
		s.beforeSave()
	}
	if s.saveErr != nil {
		return false, s.saveErr
	}
	if jobID != "b1" || userID != s.owner || s.inactive || !bytes.Equal(s.keys.KeyPair.Private.Ciphertext, current.Ciphertext) {
		return false, nil
	}
	s.keys.KeyPair.Private = replacement
	s.saved++
	return true, nil
}

const (
	testRoute        = "/api/backup/b1/passphrase/test"
	changeRoute      = "/api/backup/b1/passphrase"
	wrongPassphrase  = "incorrect horse battery staple"
	secondPassphrase = "another battery passphrase"
)

func newJobPassphraseTest(t *testing.T) (*passphraseTest, *encryptedJobStore) {
	t.Helper()
	p := newPassphraseTest(t)
	store := &encryptedJobStore{owner: "user-1", keys: p.store.keys}
	p.api.backups = store
	return p, store
}

func (p *passphraseTest) test(passphrase string) *httptest.ResponseRecorder {
	p.t.Helper()
	return serveBackup(p.t, p.api, http.MethodPost, testRoute, passphraseBody(passphrase))
}

func changeBody(current, replacement string) string {
	body, _ := json.Marshal(map[string]string{"current_passphrase": current, "new_passphrase": replacement})
	return string(body)
}

func (p *passphraseTest) change(current, replacement string) *httptest.ResponseRecorder {
	p.t.Helper()
	return serveBackup(p.t, p.api, http.MethodPut, changeRoute, changeBody(current, replacement))
}

func assertSuccess(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"success":true}` {
		t.Fatalf("response = %d %s, want only success", rec.Code, rec.Body.String())
	}
}

func TestTestingThePassphraseOfABackup(t *testing.T) {
	p, store := newJobPassphraseTest(t)
	assertAPIError(t, serveBackup(t, p.api, http.MethodPost, testRoute, `{}`), http.StatusBadRequest, ErrBackupPassphraseRequired)
	assertAPIError(t, p.test(wrongPassphrase), http.StatusBadRequest, ErrBackupPassphraseWrong)
	assertSuccess(t, p.test(testPassphrase))

	// Every key has to open, not only the newest one.
	for id := range store.keys.WrappedDataKeys {
		store.keys.WrappedDataKeys["11111111-0000-4000-8000-000000000001"] = store.keys.WrappedDataKeys[id]
		break
	}
	assertAPIError(t, p.test(testPassphrase), http.StatusConflict, ErrBackupKeyInvalid)

	store.keys.WrappedDataKeys = nil
	assertSuccess(t, p.test(testPassphrase))
	if store.saved != 0 {
		t.Error("testing changed the stored key")
	}
}

func TestChangingThePassphraseOfABackup(t *testing.T) {
	p, store := newJobPassphraseTest(t)
	assertSuccess(t, p.change(testPassphrase, secondPassphrase))
	assertAPIError(t, p.test(testPassphrase), http.StatusBadRequest, ErrBackupPassphraseWrong)
	assertSuccess(t, p.test(secondPassphrase))
	assertAPIError(t, p.change(testPassphrase, "a third passphrase"), http.StatusBadRequest, ErrBackupPassphraseWrong)
	if store.saved != 1 {
		t.Errorf("stored %d keys, want 1", store.saved)
	}
}

func TestARefusedChangeKeepsTheOldPassphrase(t *testing.T) {
	p, store := newJobPassphraseTest(t)
	for _, refused := range []struct {
		current, replacement string
		code                 APIErrorCode
	}{
		{"", secondPassphrase, ErrBackupPassphraseRequired},
		{testPassphrase, "", ErrBackupPassphraseTooShort},
		{testPassphrase, "elevenchars", ErrBackupPassphraseTooShort},
		{testPassphrase, "\u00fc\u00fc\u00fc\u00fc\u00fc\u00fc", ErrBackupPassphraseTooShort},
		{wrongPassphrase, secondPassphrase, ErrBackupPassphraseWrong},
	} {
		assertAPIError(t, p.change(refused.current, refused.replacement), http.StatusBadRequest, refused.code)
	}
	assertAPIError(t, serveBackup(t, p.api, http.MethodPut, changeRoute, `{"current_passphrase":1}`), http.StatusBadRequest, ErrInvalidBody)

	store.saveErr = errors.New("connection lost")
	assertAPIError(t, p.change(testPassphrase, secondPassphrase), http.StatusInternalServerError, ErrInternalError)
	store.saveErr = nil
	assertSuccess(t, p.test(testPassphrase))
}

func TestAChangeBasedOnAReplacedKeyIsRefused(t *testing.T) {
	p, store := newJobPassphraseTest(t)
	store.beforeSave = func() {
		pair, err := store.keys.KeyPair.ChangePassphrase(testRepositoryID, []byte(testPassphrase), []byte("the winning passphrase"))
		if err != nil {
			t.Error(err)
		}
		store.keys.KeyPair = pair
	}
	assertAPIError(t, p.change(testPassphrase, secondPassphrase), http.StatusConflict, ErrBackupPassphraseConflict)
	assertSuccess(t, p.test("the winning passphrase"))
	assertAPIError(t, p.test(secondPassphrase), http.StatusBadRequest, ErrBackupPassphraseWrong)
}

func TestPassphraseActionsAreRefused(t *testing.T) {
	for _, action := range []struct{ name, method, route, body string }{
		{"test", http.MethodPost, testRoute, passphraseBody(testPassphrase)},
		{"change", http.MethodPut, changeRoute, changeBody(testPassphrase, secondPassphrase)},
	} {
		for name, tc := range map[string]struct {
			prepare func(*passphraseTest, *encryptedJobStore)
			status  int
			code    APIErrorCode
		}{
			"for an unencrypted backup": {func(_ *passphraseTest, s *encryptedJobStore) {
				s.keys = db.BackupKeys{FormatVersion: 1, RepositoryID: testRepositoryID}
			}, http.StatusConflict, ErrBackupNotEncrypted},
			"for an unknown format":     {func(_ *passphraseTest, s *encryptedJobStore) { s.keys.FormatVersion = 3 }, http.StatusConflict, ErrBackupFormatUnsupported},
			"during deletion":           {func(_ *passphraseTest, s *encryptedJobStore) { s.inactive = true }, http.StatusConflict, ErrBackupInvalidState},
			"for another user's backup": {func(_ *passphraseTest, s *encryptedJobStore) { s.owner = "user-2" }, http.StatusNotFound, ErrBackupNotFound},
			"after too many attempts": {func(p *passphraseTest, _ *encryptedJobStore) { p.limiter.blocked = "backup-passphrase" },
				http.StatusTooManyRequests, ErrRateLimited},
			"while too many keys are derived": {func(p *passphraseTest, _ *encryptedJobStore) {
				if _, err := p.api.keyDerivations.Acquire(context.Background()); err != nil {
					p.t.Fatal(err)
				}
			}, http.StatusServiceUnavailable, ErrBackupPassphraseBusy},
			"with a damaged stored key": {func(_ *passphraseTest, s *encryptedJobStore) { s.keys.KeyPair.Private.Salt = nil },
				http.StatusConflict, ErrBackupKeyInvalid},
			"when the database fails": {func(_ *passphraseTest, s *encryptedJobStore) { s.loadErr = errors.New("connection lost") },
				http.StatusInternalServerError, ErrInternalError},
		} {
			t.Run(action.name+" "+name, func(t *testing.T) {
				p, store := newJobPassphraseTest(t)
				tc.prepare(p, store)
				assertAPIError(t, serveBackup(t, p.api, action.method, action.route, action.body), tc.status, tc.code)
				if store.saved != 0 {
					t.Error("a refused request changed the key")
				}
				if strings.Contains(p.seen.String(), "BACKUP_PASSPHRASE") {
					t.Errorf("audited although no passphrase was checked: %s", p.seen.String())
				}
			})
		}
	}
}

func TestPassphraseActionsShareOneAttemptLimitPerUser(t *testing.T) {
	p, _ := newJobPassphraseTest(t)
	p.test(testPassphrase)
	p.change(testPassphrase, secondPassphrase)
	want := []limiterCall{{"backup-passphrase", "user-1"}, {"backup-passphrase", "user-1"}}
	if !slices.Equal(p.limiter.calls, want) {
		t.Errorf("limiter calls = %+v, want %+v", p.limiter.calls, want)
	}
}

func TestPassphraseActionsAreAuditedWithoutSecrets(t *testing.T) {
	p, _ := newJobPassphraseTest(t)
	p.test(testPassphrase)
	p.test(wrongPassphrase)
	p.change(wrongPassphrase, secondPassphrase)
	p.change(testPassphrase, secondPassphrase)
	const want = "BACKUP_PASSPHRASE_TESTED b1 user-1 map[]\n" +
		"BACKUP_PASSPHRASE_REJECTED b1 user-1 map[operation:test]\n" +
		"BACKUP_PASSPHRASE_REJECTED b1 user-1 map[operation:change]\n" +
		"BACKUP_PASSPHRASE_CHANGED b1 user-1 map[]\n"
	if got := p.seen.String(); got != want {
		t.Errorf("audit and log = %q, want %q", got, want)
	}
}

func TestWrongPassphraseAtTheStartOfARestoreIsAudited(t *testing.T) {
	p := newPassphraseTest(t)
	p.refused("", http.StatusBadRequest, ErrBackupPassphraseRequired)
	if got := p.seen.String(); got != "" {
		t.Errorf("audited although no passphrase was checked: %s", got)
	}
	p.refused(passphraseBody(wrongPassphrase), http.StatusBadRequest, ErrBackupPassphraseWrong)
	if got, want := p.seen.String(), "BACKUP_PASSPHRASE_REJECTED b1 user-1 map[operation:restore]\n"; got != want {
		t.Errorf("audit and log = %q, want %q", got, want)
	}

	p.store.previewErr = errors.New("connection lost")
	p.refused(passphraseBody(wrongPassphrase), http.StatusBadRequest, ErrBackupPassphraseWrong)
	if got, want := p.seen.String(), "BACKUP_PASSPHRASE_REJECTED p1 user-1 map[operation:restore]\n"; !strings.HasSuffix(got, want) {
		t.Errorf("audit and log = %q, want it to end with %q", got, want)
	}
}
