package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"backend/internal/auth"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/totp2fa"

	"github.com/pquerna/otp/totp"
)

type auditedEvent struct {
	action        db.AuditAction
	target, actor string
	details       map[string]interface{}
}

// auditUsers adds the lookups and second-factor methods the audited flows need.
type auditUsers struct {
	*fakeUserStore
	locks bool
}

func (f *auditUsers) GetUserByIDContext(_ context.Context, id string) (*db.User, error) {
	for _, u := range f.users {
		if u.ID == id {
			return u, nil
		}
	}
	return nil, sql.ErrNoRows
}

func (f *auditUsers) ConsumeTOTPStep(context.Context, string, int64) (bool, error) { return true, nil }

func (f *auditUsers) ConsumeTOTPBackupCode(context.Context, string, string) (bool, error) {
	return true, nil
}

func (f *auditUsers) IncrementTOTPFailed(string, int, time.Duration) (bool, error) {
	return f.locks, nil
}

type auditTokens struct {
	fakeTokenStore
	resetUser string
	resetErr  error

	emailChangeHashes [2]string // current address, new address
}

func (f *auditTokens) ClaimPasswordResetToken(context.Context, string, string) (string, error) {
	return f.resetUser, f.resetErr
}

func (f *auditTokens) CreateEmailChangeToken(currentHash, newHash, _, _ string, _ time.Time) error {
	f.emailChangeHashes = [2]string{currentHash, newHash}
	return nil
}

func newAuditedAccountAPI(users db.UserStore, tokens db.AuthTokenStore, settings db.SettingsStore) (*accountAPI, chan auditedEvent) {
	events := make(chan auditedEvent, 10)
	return newAccountAPI(accountDependencies{
		users:         users,
		tokens:        tokens,
		settings:      settings,
		encryptionKey: totpVerificationTestEncryptionKey,
		jwtSecret:     totpVerificationTestJWTSecret,
		rateLimiter:   allowAllFileRateLimiter{},
		requestEnv: requestEnv{
			requireUserID: requireAuthenticatedUserID,
			logf:          func(*http.Request, string, ...any) {},
			writeAudit: func(_ *http.Request, action db.AuditAction, target, actor string, details map[string]interface{}) {
				events <- auditedEvent{action, target, actor, details}
			},
		},
	}), events
}

func postAudited(handler http.HandlerFunc, body, userID string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	if userID != "" {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: userID}))
	}
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

// assertAudited waits for one event, since password resets audit in the
// background, and checks its exact content, so no secret can slip in.
func assertAudited(t *testing.T, events chan auditedEvent, want auditedEvent) {
	t.Helper()
	select {
	case got := <-events:
		gotJSON, _ := json.Marshal(got.details)
		wantJSON, _ := json.Marshal(want.details)
		if got.action != want.action || got.target != want.target || got.actor != want.actor || string(gotJSON) != string(wantJSON) {
			t.Fatalf("audit = %+v, want %+v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no audit entry, want %s", want.action)
	}
	assertNotAudited(t, events)
}

func assertNotAudited(t *testing.T, events chan auditedEvent) {
	t.Helper()
	select {
	case got := <-events:
		t.Fatalf("unexpected audit entry %+v", got)
	default:
	}
}

func TestPasswordResetIsAudited(t *testing.T) {
	users := &auditUsers{fakeUserStore: newFakeUserStore()}
	users.add(&db.User{ID: "user-1", Email: "a@example.test", Active: true})

	t.Run("requests are audited while responses stay identical", func(t *testing.T) {
		api, events := newAuditedAccountAPI(users, &auditTokens{}, &fakeSettingsStore{})
		known := postAudited(api.handleForgotPassword, `{"email":"a@example.test"}`, "")
		assertAudited(t, events, auditedEvent{db.AuditPasswordResetRequested, "a@example.test", "user-1", nil})
		unknown := postAudited(api.handleForgotPassword, `{"email":"nobody@example.test"}`, "")
		assertAudited(t, events, auditedEvent{db.AuditPasswordResetRequested, "nobody@example.test", "", map[string]interface{}{"reason": "no_such_user"}})
		if known.Code != http.StatusOK || known.Code != unknown.Code || known.Body.String() != unknown.Body.String() {
			t.Fatalf("responses differ: %d %s / %d %s", known.Code, known.Body, unknown.Code, unknown.Body)
		}
	})

	t.Run("text that is not an email address is not stored", func(t *testing.T) {
		for _, input := range []string{"pasted-password", "name <a@example.test>", strings.Repeat("a", 300) + "@example.test"} {
			api, events := newAuditedAccountAPI(users, &auditTokens{}, &fakeSettingsStore{})
			body, _ := json.Marshal(map[string]string{"email": input})
			if rec := postAudited(api.handleForgotPassword, string(body), ""); rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body)
			}
			assertAudited(t, events, auditedEvent{db.AuditPasswordResetRequested, "", "", map[string]interface{}{"reason": "no_such_user"}})
		}
	})

	t.Run("a failed lookup is still audited", func(t *testing.T) {
		broken := &auditUsers{fakeUserStore: newFakeUserStore()}
		broken.lookupErr = errors.New("database unavailable")
		api, events := newAuditedAccountAPI(broken, &auditTokens{}, &fakeSettingsStore{})
		if rec := postAudited(api.handleForgotPassword, `{"email":"a@example.test"}`, ""); rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body)
		}
		assertAudited(t, events, auditedEvent{db.AuditPasswordResetRequested, "a@example.test", "", map[string]interface{}{"reason": "lookup_failed"}})
	})

	const body = `{"token":"raw-reset-token","new_password":"BrandNewPassword-456"}`
	t.Run("completion is audited", func(t *testing.T) {
		api, events := newAuditedAccountAPI(users, &auditTokens{resetUser: "user-1"}, &fakeSettingsStore{})
		if rec := postAudited(api.handleResetPassword, body, ""); rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body)
		}
		assertAudited(t, events, auditedEvent{db.AuditPasswordResetCompleted, "user-1", "user-1", nil})
	})

	t.Run("an invalid token is not a completion", func(t *testing.T) {
		api, events := newAuditedAccountAPI(users, &auditTokens{resetErr: sql.ErrNoRows}, &fakeSettingsStore{})
		assertAPIError(t, postAudited(api.handleResetPassword, body, ""), http.StatusBadRequest, ErrResetTokenInvalid)
		assertNotAudited(t, events)
	})
}

func TestEmailChangeIsAudited(t *testing.T) {
	users := &auditUsers{fakeUserStore: newFakeUserStore()}
	users.add(&db.User{ID: "user-1", Email: "a@example.test", Active: true})

	t.Run("request", func(t *testing.T) {
		password, err := crypto.EncryptWithDomain("smtp-password", totpVerificationTestEncryptionKey, crypto.DomainSMTPPassword)
		if err != nil {
			t.Fatal(err)
		}
		// The loopback host is refused before any connection, so delivery fails
		// after the token exists; the request must be audited regardless.
		tokens := &auditTokens{}
		settings := &fakeSettingsStore{smtp: &db.InstanceSMTPSettings{SMTPHost: "127.0.0.1", SMTPPort: 587, SMTPPasswordEnc: password}}
		api, events := newAuditedAccountAPI(users, tokens, settings)
		assertAPIError(t, postAudited(api.handleChangeEmail, `{"new_email":"new@example.test"}`, "user-1"), http.StatusInternalServerError, ErrInternalError)
		assertAudited(t, events, auditedEvent{db.AuditEmailChangeRequested, "user-1", "user-1",
			map[string]interface{}{"old_email": "a@example.test", "new_email": "new@example.test"}})
		if h := tokens.emailChangeHashes; h[0] == "" || h[1] == "" || h[0] == h[1] {
			t.Fatalf("token hashes = %q, want a separate token for each address", h)
		}
	})

	t.Run("a pending confirmation is not a change", func(t *testing.T) {
		tokens := &auditTokens{fakeTokenStore: fakeTokenStore{emailChange: db.EmailChangeConfirmation{UserID: "user-1", NewEmail: "new@example.test"}}}
		api, events := newAuditedAccountAPI(users, tokens, &fakeSettingsStore{})
		if rec := postAudited(api.handleConfirmEmailChange, `{"token":"raw-email-token"}`, ""); rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body)
		}
		assertNotAudited(t, events)
	})

	t.Run("confirmation", func(t *testing.T) {
		tokens := &auditTokens{fakeTokenStore: fakeTokenStore{emailChange: db.EmailChangeConfirmation{UserID: "user-1", NewEmail: "new@example.test", Completed: true}}}
		api, events := newAuditedAccountAPI(users, tokens, &fakeSettingsStore{})
		if rec := postAudited(api.handleConfirmEmailChange, `{"token":"raw-email-token"}`, ""); rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body)
		}
		assertAudited(t, events, auditedEvent{db.AuditEmailChanged, "user-1", "user-1", map[string]interface{}{"new_email": "new@example.test"}})
	})
}

// scopeRateLimiter refuses one scope and records every check.
type scopeRateLimiter struct {
	refuse string
	checks [][2]string // scope, key
}

func (l *scopeRateLimiter) Allow(_ context.Context, scope, key string, _ int, _ time.Duration) bool {
	l.checks = append(l.checks, [2]string{scope, key})
	return scope != l.refuse
}

func TestEmailChangeIsLimitedPerAccountAndRecipient(t *testing.T) {
	password, err := crypto.EncryptWithDomain("smtp-password", totpVerificationTestEncryptionKey, crypto.DomainSMTPPassword)
	if err != nil {
		t.Fatal(err)
	}
	users := &auditUsers{fakeUserStore: newFakeUserStore()}
	users.add(&db.User{ID: "user-1", Email: "a@example.test", Active: true})
	settings := &fakeSettingsStore{smtp: &db.InstanceSMTPSettings{SMTPHost: "127.0.0.1", SMTPPort: 587, SMTPPasswordEnc: password}}

	for scope, wantKey := range map[string]string{
		"change-email-user":      "user-1",
		"change-email-recipient": hashToken("new@example.test"),
	} {
		t.Run(scope, func(t *testing.T) {
			tokens := &auditTokens{}
			limiter := &scopeRateLimiter{refuse: scope}
			api, events := newAuditedAccountAPI(users, tokens, settings)
			api.rateLimiter = limiter
			assertAPIError(t, postAudited(api.handleChangeEmail, `{"new_email":"New@example.test"}`, "user-1"), http.StatusTooManyRequests, ErrRateLimited)
			if last := limiter.checks[len(limiter.checks)-1]; last != [2]string{scope, wantKey} {
				t.Fatalf("last check = %v, want %s keyed by %s and nothing after it", last, scope, wantKey)
			}
			if tokens.emailChangeHashes != [2]string{} {
				t.Fatal("a refused request replaced the pending change")
			}
			assertNotAudited(t, events)
		})
	}
}

func TestLoginSecondFactorIsAudited(t *testing.T) {
	secret, err := crypto.EncryptWithDomain(totpVerificationTestSecret, totpVerificationTestEncryptionKey, crypto.DomainTOTPSecret)
	if err != nil {
		t.Fatal(err)
	}
	validCode, err := totp.GenerateCode(totpVerificationTestSecret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	backupCodes, backupHashes, err := totp2fa.GenerateBackupCodes()
	if err != nil {
		t.Fatal(err)
	}
	failed := func(reason string) auditedEvent {
		return auditedEvent{db.Audit2FAFailed, "user-1", "user-1", map[string]interface{}{"operation": "login", "reason": reason}}
	}
	verified := func(method string) auditedEvent {
		return auditedEvent{db.Audit2FAVerified, "user-1", "user-1", map[string]interface{}{"method": method}}
	}

	for _, tc := range []struct {
		name        string
		code        string
		locks       bool
		lockedUntil sql.NullTime
		status      int
		want        auditedEvent
	}{
		{name: "valid code", code: validCode, status: http.StatusAccepted, want: verified("totp")},
		{name: "backup code", code: backupCodes[0], status: http.StatusAccepted, want: verified("backup_code")},
		{name: "invalid code", code: "not-a-code", status: http.StatusUnauthorized, want: failed("invalid_code")},
		{name: "invalid code that locks", code: "not-a-code", locks: true, status: http.StatusTooManyRequests, want: failed("invalid_code")},
		{name: "already locked", code: validCode, lockedUntil: sql.NullTime{Time: time.Now().Add(time.Hour), Valid: true},
			status: http.StatusTooManyRequests, want: failed("locked")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			users := &auditUsers{fakeUserStore: newFakeUserStore(), locks: tc.locks}
			user := &db.User{ID: "user-1", Email: "a@example.test", Active: true, MustChangePassword: true, TotpEnabled: true,
				TotpSecretEnc: secret, TotpBackupCodes: db.StringArray(backupHashes), TotpLockedUntil: tc.lockedUntil}
			users.add(user)
			api, events := newAuditedAccountAPI(users, &auditTokens{}, &fakeSettingsStore{})
			session, err := auth.Generate2FATempToken(user, api.jwtSecret)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(TOTPVerifyRequest{TempSession: session, Code: tc.code})
			if rec := postAudited(api.handleTOTP, string(body), ""); rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body)
			}
			assertAudited(t, events, tc.want)
		})
	}
}

func TestDisableSecondFactorFailureIsAudited(t *testing.T) {
	secret, err := crypto.EncryptWithDomain(totpVerificationTestSecret, totpVerificationTestEncryptionKey, crypto.DomainTOTPSecret)
	if err != nil {
		t.Fatal(err)
	}
	users := &auditUsers{fakeUserStore: newFakeUserStore()}
	users.add(&db.User{ID: "user-1", Email: "a@example.test", Active: true, TotpEnabled: true, TotpSecretEnc: secret})
	api, events := newAuditedAccountAPI(users, &auditTokens{}, &fakeSettingsStore{})

	assertAPIError(t, postAudited(api.handle2FADisable, `{"code":"not-a-code"}`, "user-1"), http.StatusBadRequest, ErrTotpInvalidCode)
	assertAudited(t, events, auditedEvent{db.Audit2FAFailed, "user-1", "user-1",
		map[string]interface{}{"operation": "disable", "reason": "invalid_code"}})
}
