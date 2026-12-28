package auth

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/totp2fa"

	"github.com/pquerna/otp/totp"
)

const (
	testLoginJWTSecret     = "test-jwt-secret-at-least-32-bytes-long!!"
	testLoginEncryptionKey = "test-encryption-secret"
	testLoginTOTPSecret    = "JBSWY3DPEHPK3PXP"
)

type fakeLoginUserStore struct {
	db.UserStore

	usersByEmail map[string]*db.User
	usersByID    map[string]*db.User
	lookupErr    error

	incrementLoginLocked bool
	incrementLoginErr    error
	incrementedLogin     []string
	resetLogin           []string
	lastLoginUpdated     []string
	lastLoginAt          time.Time

	consumeStepResult   bool
	consumeStepErr      error
	consumeBackupResult bool
	consumeBackupErr    error
	incrementTOTPLocked bool
	incrementTOTPErr    error
	incrementedTOTP     []string
}

func newFakeLoginUserStore() *fakeLoginUserStore {
	return &fakeLoginUserStore{
		usersByEmail:        map[string]*db.User{},
		usersByID:           map[string]*db.User{},
		consumeStepResult:   true,
		consumeBackupResult: true,
		lastLoginAt:         time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC),
	}
}

func (f *fakeLoginUserStore) add(u *db.User) {
	f.usersByEmail[u.Email] = u
	f.usersByID[u.ID] = u
}

func (f *fakeLoginUserStore) GetUserByEmail(_ context.Context, email string) (*db.User, error) {
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	u, ok := f.usersByEmail[email]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return u, nil
}

func (f *fakeLoginUserStore) GetUserByIDContext(_ context.Context, id string) (*db.User, error) {
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	u, ok := f.usersByID[id]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return u, nil
}

func (f *fakeLoginUserStore) IncrementLoginFailed(userID string, _ int, _ time.Duration) (bool, error) {
	f.incrementedLogin = append(f.incrementedLogin, userID)
	return f.incrementLoginLocked, f.incrementLoginErr
}

func (f *fakeLoginUserStore) ResetLoginFailed(userID string) error {
	f.resetLogin = append(f.resetLogin, userID)
	return nil
}

func (f *fakeLoginUserStore) UpdateLastLoginAt(userID string) (time.Time, error) {
	f.lastLoginUpdated = append(f.lastLoginUpdated, userID)
	return f.lastLoginAt, nil
}

func (f *fakeLoginUserStore) ConsumeTOTPStep(context.Context, string, int64) (bool, error) {
	return f.consumeStepResult, f.consumeStepErr
}

func (f *fakeLoginUserStore) ConsumeTOTPBackupCode(context.Context, string, string) (bool, error) {
	return f.consumeBackupResult, f.consumeBackupErr
}

func (f *fakeLoginUserStore) IncrementTOTPFailed(userID string, _ int, _ time.Duration) (bool, error) {
	f.incrementedTOTP = append(f.incrementedTOTP, userID)
	return f.incrementTOTPLocked, f.incrementTOTPErr
}

type storedRefresh struct {
	tokenHash    string
	userID       string
	tokenVersion int64
	expiresAt    time.Time
	userAgent    string
}

type fakeLoginTokenStore struct {
	db.AuthTokenStore

	stored   []storedRefresh
	storeErr error
}

func (f *fakeLoginTokenStore) StoreRefreshToken(_ context.Context, tokenHash, userID string, tokenVersion int64, expiresAt time.Time, userAgent string) error {
	if f.storeErr != nil {
		return f.storeErr
	}
	f.stored = append(f.stored, storedRefresh{
		tokenHash:    tokenHash,
		userID:       userID,
		tokenVersion: tokenVersion,
		expiresAt:    expiresAt,
		userAgent:    userAgent,
	})
	return nil
}

func testLoginService(users *fakeLoginUserStore, tokens *fakeLoginTokenStore, now time.Time) *LoginService {
	return NewLoginService(LoginConfig{
		Users:             users,
		Tokens:            tokens,
		JWTSecret:         testLoginJWTSecret,
		EncryptionKey:     testLoginEncryptionKey,
		DummyPasswordHash: "dummy-hash",
		Now:               func() time.Time { return now },
		CheckPassword:     func(password, hash string) bool { return password == hash },
	})
}

func TestLoginWithPassword_AllOutcomes(t *testing.T) {
	fixedNow := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)

	t.Run("active user without 2FA or forced change gets a session", func(t *testing.T) {
		users := newFakeLoginUserStore()
		tokens := &fakeLoginTokenStore{}
		users.add(&db.User{ID: "u1", Email: "a@example.test", PasswordHash: "secret", Active: true, Role: "USER"})
		svc := testLoginService(users, tokens, fixedNow)

		res, err := svc.LoginWithPassword(context.Background(), "a@example.test", "secret", "TestAgent/1.0")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeSession || res.Session == nil {
			t.Fatalf("outcome = %q, session = %v, want session", res.Outcome, res.Session)
		}
		if len(users.resetLogin) != 1 || users.resetLogin[0] != "u1" {
			t.Fatalf("resetLogin = %v, want [u1]", users.resetLogin)
		}
		if len(tokens.stored) != 1 {
			t.Fatalf("stored refresh tokens = %d, want 1", len(tokens.stored))
		}
		wantExpiry := fixedNow.Add(SessionLifetime)
		if !tokens.stored[0].expiresAt.Equal(wantExpiry) || !res.Session.ExpiresAt.Equal(wantExpiry) {
			t.Fatalf("expiresAt = %v / %v, want %v", tokens.stored[0].expiresAt, res.Session.ExpiresAt, wantExpiry)
		}
		if tokens.stored[0].tokenHash != HashToken(res.Session.RefreshToken) {
			t.Fatalf("stored token hash does not match returned refresh token")
		}
		if tokens.stored[0].userAgent != "TestAgent/1.0" {
			t.Fatalf("userAgent = %q, want TestAgent/1.0", tokens.stored[0].userAgent)
		}
		claims, err := ValidateToken(res.Session.AccessToken, testLoginJWTSecret)
		if err != nil || claims.UserID != "u1" || RequireAuthenticated(claims) != nil {
			t.Fatalf("invalid access token: claims=%+v err=%v", claims, err)
		}
		if res.Audit == nil || res.Audit.Action != db.AuditLoginSuccess || res.Audit.Target != "a@example.test" || res.Audit.Actor != "u1" {
			t.Fatalf("audit = %+v, want AuditLoginSuccess", res.Audit)
		}
	})

	t.Run("2FA user gets totp_required with temp token and no refresh session", func(t *testing.T) {
		users := newFakeLoginUserStore()
		tokens := &fakeLoginTokenStore{}
		users.add(&db.User{ID: "u1", Email: "a@example.test", PasswordHash: "secret", Active: true, TotpEnabled: true})
		svc := testLoginService(users, tokens, fixedNow)

		res, err := svc.LoginWithPassword(context.Background(), "a@example.test", "secret", "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeTOTPRequired {
			t.Fatalf("outcome = %q, want %q", res.Outcome, LoginOutcomeTOTPRequired)
		}
		claims, err := Validate2FATempToken(res.TempSession, testLoginJWTSecret)
		if err != nil || claims.UserID != "u1" || claims.MustChangePassword {
			t.Fatalf("temp token claims = %+v, err = %v", claims, err)
		}
		if len(tokens.stored) != 0 {
			t.Fatalf("stored %d refresh tokens, want 0", len(tokens.stored))
		}
		if res.Audit == nil || res.Audit.Action != db.AuditLoginSuccess {
			t.Fatalf("audit = %+v, want AuditLoginSuccess", res.Audit)
		}
	})

	t.Run("must_change_password takes precedence over 2FA and issues must-change token", func(t *testing.T) {
		users := newFakeLoginUserStore()
		tokens := &fakeLoginTokenStore{}
		users.add(&db.User{ID: "u1", Email: "a@example.test", PasswordHash: "secret", Active: true, MustChangePassword: true, TotpEnabled: true})
		svc := testLoginService(users, tokens, fixedNow)

		res, err := svc.LoginWithPassword(context.Background(), "a@example.test", "secret", "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeMustChangePassword {
			t.Fatalf("outcome = %q, want %q", res.Outcome, LoginOutcomeMustChangePassword)
		}
		claims, err := ValidateToken(res.TempSession, testLoginJWTSecret)
		if err != nil || !claims.MustChangePassword || claims.TwoFAPending {
			t.Fatalf("temp token claims = %+v, err = %v", claims, err)
		}
		if len(tokens.stored) != 0 {
			t.Fatalf("stored %d refresh tokens, want 0", len(tokens.stored))
		}
	})

	t.Run("unknown email still runs password check against dummy hash", func(t *testing.T) {
		users := newFakeLoginUserStore()
		tokens := &fakeLoginTokenStore{}
		var checkedHashes []string
		svc := NewLoginService(LoginConfig{
			Users:             users,
			Tokens:            tokens,
			JWTSecret:         testLoginJWTSecret,
			DummyPasswordHash: "dummy-bcrypt-hash",
			Now:               func() time.Time { return fixedNow },
			CheckPassword: func(_, hash string) bool {
				checkedHashes = append(checkedHashes, hash)
				return false
			},
		})

		res, err := svc.LoginWithPassword(context.Background(), "nobody@example.test", "secret", "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionInvalidCredentials {
			t.Fatalf("result = %+v, want rejected invalid_credentials", res)
		}
		if len(checkedHashes) != 1 || checkedHashes[0] != "dummy-bcrypt-hash" {
			t.Fatalf("checked hashes = %v, want [dummy-bcrypt-hash]", checkedHashes)
		}
		if res.Audit == nil || res.Audit.Action != db.AuditLoginFailed || res.Audit.Actor != "" || res.Audit.Details["reason"] != "no_such_user" {
			t.Fatalf("audit = %+v, want AuditLoginFailed no_such_user", res.Audit)
		}
	})

	t.Run("wrong password increments attempts and returns invalid credentials", func(t *testing.T) {
		users := newFakeLoginUserStore()
		tokens := &fakeLoginTokenStore{}
		users.add(&db.User{ID: "u1", Email: "a@example.test", PasswordHash: "secret", Active: true})
		svc := testLoginService(users, tokens, fixedNow)

		res, err := svc.LoginWithPassword(context.Background(), "a@example.test", "wrong", "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionInvalidCredentials || res.AccountJustLocked {
			t.Fatalf("result = %+v, want invalid_credentials without lock", res)
		}
		if len(users.incrementedLogin) != 1 || users.incrementedLogin[0] != "u1" {
			t.Fatalf("incrementedLogin = %v, want [u1]", users.incrementedLogin)
		}
		if res.Audit == nil || res.Audit.Action != db.AuditLoginFailed || res.Audit.Details["reason"] != "bad_password" {
			t.Fatalf("audit = %+v, want bad_password", res.Audit)
		}
	})

	t.Run("wrong password that triggers lockout returns account_locked with AccountJustLocked", func(t *testing.T) {
		users := newFakeLoginUserStore()
		users.incrementLoginLocked = true
		tokens := &fakeLoginTokenStore{}
		users.add(&db.User{ID: "u1", Email: "a@example.test", PasswordHash: "secret", Active: true})
		svc := testLoginService(users, tokens, fixedNow)

		res, err := svc.LoginWithPassword(context.Background(), "a@example.test", "wrong", "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionAccountLocked || !res.AccountJustLocked {
			t.Fatalf("result = %+v, want account_locked with AccountJustLocked", res)
		}
		if res.Audit == nil || res.Audit.Action != db.AuditLoginFailed || res.Audit.Details["reason"] != "bad_password" {
			t.Fatalf("audit = %+v, want bad_password", res.Audit)
		}
	})

	t.Run("already locked account rejects without touching counters or auditing", func(t *testing.T) {
		users := newFakeLoginUserStore()
		tokens := &fakeLoginTokenStore{}
		users.add(&db.User{
			ID:               "u1",
			Email:            "a@example.test",
			PasswordHash:     "secret",
			Active:           true,
			LoginLockedUntil: sql.NullTime{Time: fixedNow.Add(10 * time.Minute), Valid: true},
		})
		svc := testLoginService(users, tokens, fixedNow)

		res, err := svc.LoginWithPassword(context.Background(), "a@example.test", "secret", "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionAccountLocked || res.AccountJustLocked {
			t.Fatalf("result = %+v, want account_locked without AccountJustLocked", res)
		}
		if len(users.incrementedLogin) != 0 || len(users.resetLogin) != 0 || res.Audit != nil {
			t.Fatalf("unexpected side effects: inc=%v reset=%v audit=%+v", users.incrementedLogin, users.resetLogin, res.Audit)
		}
	})

	t.Run("disabled account is only revealed after the correct password", func(t *testing.T) {
		users := newFakeLoginUserStore()
		tokens := &fakeLoginTokenStore{}
		users.add(&db.User{ID: "u1", Email: "a@example.test", PasswordHash: "secret", Active: false})
		svc := testLoginService(users, tokens, fixedNow)

		wrongRes, err := svc.LoginWithPassword(context.Background(), "a@example.test", "wrong", "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if wrongRes.Outcome != LoginOutcomeRejected || wrongRes.Rejection != RejectionInvalidCredentials {
			t.Fatalf("wrong password on disabled account = %+v, want invalid_credentials", wrongRes)
		}
		if wrongRes.Audit == nil || wrongRes.Audit.Details["reason"] != "bad_password" {
			t.Fatalf("audit = %+v, want bad_password", wrongRes.Audit)
		}

		rightRes, err := svc.LoginWithPassword(context.Background(), "a@example.test", "secret", "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if rightRes.Outcome != LoginOutcomeRejected || rightRes.Rejection != RejectionUserDisabled {
			t.Fatalf("correct password on disabled account = %+v, want user_disabled", rightRes)
		}
		if len(users.resetLogin) != 0 {
			t.Fatalf("resetLogin = %v, want empty for disabled account", users.resetLogin)
		}
		if rightRes.Audit == nil || rightRes.Audit.Action != db.AuditLoginFailed || rightRes.Audit.Details["reason"] != "disabled" {
			t.Fatalf("audit = %+v, want AuditLoginFailed disabled", rightRes.Audit)
		}
	})

	t.Run("store error during session creation still preserves AuditLoginSuccess", func(t *testing.T) {
		users := newFakeLoginUserStore()
		tokens := &fakeLoginTokenStore{storeErr: errors.New("db down")}
		users.add(&db.User{ID: "u1", Email: "a@example.test", PasswordHash: "secret", Active: true})
		svc := testLoginService(users, tokens, fixedNow)

		res, err := svc.LoginWithPassword(context.Background(), "a@example.test", "secret", "UA")
		if err == nil {
			t.Fatal("expected error from StoreRefreshToken")
		}
		if res.Audit == nil || res.Audit.Action != db.AuditLoginSuccess {
			t.Fatalf("audit = %+v, want AuditLoginSuccess even on session store error", res.Audit)
		}
	})
}

func TestLoginRejectsAccountChangedBeforeSessionIsStored(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	secret, err := crypto.EncryptWithDomain(testLoginTOTPSecret, testLoginEncryptionKey, crypto.DomainTOTPSecret)
	if err != nil {
		t.Fatal(err)
	}
	code, err := totp.GenerateCode(testLoginTOTPSecret, now)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name        string
		storeErr    error
		totp        bool
		want        LoginRejection
		auditReason string
	}{
		{"password login, credentials changed", db.ErrSessionCredentialsChanged, false, RejectionInvalidCredentials, "credentials_changed"},
		{"password login, suspended", db.ErrSessionUserDisabled, false, RejectionUserDisabled, "disabled"},
		{"second factor, credentials changed", db.ErrSessionCredentialsChanged, true, RejectionTOTPSessionInvalid, ""},
		{"second factor, suspended", db.ErrSessionUserDisabled, true, RejectionUserDisabled, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			users := newFakeLoginUserStore()
			u := &db.User{ID: "u1", Email: "a@example.test", PasswordHash: "secret", Active: true, TokenVersion: 3, TotpEnabled: tc.totp, TotpSecretEnc: secret}
			users.add(u)
			svc := testLoginService(users, &fakeLoginTokenStore{storeErr: tc.storeErr}, now)

			var res LoginResult
			var err error
			if tc.totp {
				temp, terr := Generate2FATempToken(u, testLoginJWTSecret)
				if terr != nil {
					t.Fatal(terr)
				}
				res, err = svc.LoginWithTOTP(context.Background(), temp, code, "UA")
			} else {
				res, err = svc.LoginWithPassword(context.Background(), u.Email, "secret", "UA")
			}
			if err != nil || res.Outcome != LoginOutcomeRejected || res.Rejection != tc.want || res.Session != nil {
				t.Fatalf("result = %+v, err = %v, want rejection %q", res, err, tc.want)
			}
			if len(users.lastLoginUpdated) != 0 {
				t.Fatalf("a rejected login updated last_login_at: %v", users.lastLoginUpdated)
			}
			if tc.auditReason != "" && (res.Audit == nil || res.Audit.Action != db.AuditLoginFailed || res.Audit.Details["reason"] != tc.auditReason) {
				t.Fatalf("audit = %+v, want AuditLoginFailed %s", res.Audit, tc.auditReason)
			}
		})
	}
}

func TestLoginWithTOTP_AllOutcomes(t *testing.T) {
	fixedNow := time.Now().UTC().Truncate(time.Second)
	encSecret, err := crypto.EncryptWithDomain(testLoginTOTPSecret, testLoginEncryptionKey, crypto.DomainTOTPSecret)
	if err != nil {
		t.Fatalf("encrypt secret: %v", err)
	}
	validCode, err := totp.GenerateCode(testLoginTOTPSecret, fixedNow)
	if err != nil {
		t.Fatalf("generate totp code: %v", err)
	}
	backupCodes, backupHashes, err := totp2fa.GenerateBackupCodes()
	if err != nil {
		t.Fatalf("generate backup codes: %v", err)
	}

	makeUser := func(mutate func(*db.User)) (*db.User, string) {
		u := &db.User{
			ID:              "u1",
			Email:           "a@example.test",
			Active:          true,
			Role:            "USER",
			TokenVersion:    2,
			TotpEnabled:     true,
			TotpSecretEnc:   encSecret,
			TotpBackupCodes: db.StringArray(backupHashes),
		}
		if mutate != nil {
			mutate(u)
		}
		tok, err := Generate2FATempToken(u, testLoginJWTSecret)
		if err != nil {
			t.Fatalf("generate 2FA temp token: %v", err)
		}
		return u, tok
	}

	t.Run("valid TOTP code starts a session with SessionLifetime", func(t *testing.T) {
		users := newFakeLoginUserStore()
		tokens := &fakeLoginTokenStore{}
		u, temp := makeUser(nil)
		users.add(u)
		svc := testLoginService(users, tokens, fixedNow)

		res, err := svc.LoginWithTOTP(context.Background(), temp, validCode, "Agent/2.0")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeSession || res.Session == nil {
			t.Fatalf("result = %+v, want session", res)
		}
		if len(tokens.stored) != 1 || tokens.stored[0].tokenVersion != u.TokenVersion {
			t.Fatalf("stored = %+v, want one session for token version %d", tokens.stored, u.TokenVersion)
		}
		if !res.Session.ExpiresAt.Equal(fixedNow.Add(SessionLifetime)) {
			t.Fatalf("expiresAt = %v, want %v", res.Session.ExpiresAt, fixedNow.Add(SessionLifetime))
		}
		if res.Audit == nil || res.Audit.Action != db.Audit2FAVerified || res.Audit.Details["method"] != "totp" {
			t.Fatalf("audit = %+v, want Audit2FAVerified totp", res.Audit)
		}
	})

	t.Run("valid backup code starts a session even when TOTP secret is unreadable", func(t *testing.T) {
		users := newFakeLoginUserStore()
		tokens := &fakeLoginTokenStore{}
		u, temp := makeUser(func(u *db.User) { u.TotpSecretEnc = "unreadable-ciphertext" })
		users.add(u)
		svc := testLoginService(users, tokens, fixedNow)

		res, err := svc.LoginWithTOTP(context.Background(), temp, backupCodes[0], "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeSession || res.Session == nil {
			t.Fatalf("result = %+v, want session", res)
		}
		if res.Audit == nil || res.Audit.Action != db.Audit2FAVerified || res.Audit.Details["method"] != "backup_code" {
			t.Fatalf("audit = %+v, want Audit2FAVerified backup_code", res.Audit)
		}
	})

	t.Run("valid TOTP with must_change_password returns must_change_password without session", func(t *testing.T) {
		users := newFakeLoginUserStore()
		tokens := &fakeLoginTokenStore{}
		u, temp := makeUser(func(u *db.User) { u.MustChangePassword = true })
		users.add(u)
		svc := testLoginService(users, tokens, fixedNow)

		res, err := svc.LoginWithTOTP(context.Background(), temp, validCode, "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeMustChangePassword {
			t.Fatalf("outcome = %q, want %q", res.Outcome, LoginOutcomeMustChangePassword)
		}
		claims, err := ValidateToken(res.TempSession, testLoginJWTSecret)
		if err != nil || !claims.MustChangePassword || claims.TwoFAPending {
			t.Fatalf("claims = %+v, err = %v", claims, err)
		}
		if len(tokens.stored) != 0 {
			t.Fatalf("stored %d refresh tokens, want 0", len(tokens.stored))
		}
		if res.Audit == nil || res.Audit.Action != db.Audit2FAVerified {
			t.Fatalf("audit = %+v, want Audit2FAVerified", res.Audit)
		}
	})

	t.Run("invalid temp session token is rejected", func(t *testing.T) {
		svc := testLoginService(newFakeLoginUserStore(), &fakeLoginTokenStore{}, fixedNow)
		res, err := svc.LoginWithTOTP(context.Background(), "not-a-jwt", validCode, "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionTOTPSessionInvalid || res.Audit != nil {
			t.Fatalf("result = %+v, want totp_session_invalid", res)
		}
	})

	t.Run("missing user is rejected as invalid temp session", func(t *testing.T) {
		_, temp := makeUser(nil)
		svc := testLoginService(newFakeLoginUserStore(), &fakeLoginTokenStore{}, fixedNow)
		res, err := svc.LoginWithTOTP(context.Background(), temp, validCode, "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionTOTPSessionInvalid {
			t.Fatalf("result = %+v, want totp_session_invalid", res)
		}
	})

	t.Run("disabled account is rejected with user_disabled", func(t *testing.T) {
		users := newFakeLoginUserStore()
		u, temp := makeUser(func(u *db.User) { u.Active = false })
		users.add(u)
		svc := testLoginService(users, &fakeLoginTokenStore{}, fixedNow)

		res, err := svc.LoginWithTOTP(context.Background(), temp, validCode, "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionUserDisabled || res.Audit != nil {
			t.Fatalf("result = %+v, want user_disabled without audit", res)
		}
	})

	t.Run("stale token version is rejected as invalid temp session", func(t *testing.T) {
		users := newFakeLoginUserStore()
		u, temp := makeUser(nil)
		u.TokenVersion++
		users.add(u)
		svc := testLoginService(users, &fakeLoginTokenStore{}, fixedNow)

		res, err := svc.LoginWithTOTP(context.Background(), temp, validCode, "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionTOTPSessionInvalid {
			t.Fatalf("result = %+v, want totp_session_invalid", res)
		}
	})

	t.Run("disabled 2FA is rejected with totp_not_enabled", func(t *testing.T) {
		users := newFakeLoginUserStore()
		u, temp := makeUser(func(u *db.User) { u.TotpEnabled = false })
		users.add(u)
		svc := testLoginService(users, &fakeLoginTokenStore{}, fixedNow)

		res, err := svc.LoginWithTOTP(context.Background(), temp, validCode, "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionTOTPNotEnabled {
			t.Fatalf("result = %+v, want totp_not_enabled", res)
		}
	})

	t.Run("locked TOTP rejects with remaining RetryAfter and locked audit", func(t *testing.T) {
		users := newFakeLoginUserStore()
		u, temp := makeUser(func(u *db.User) {
			u.TotpLockedUntil = sql.NullTime{Time: fixedNow.Add(45 * time.Second), Valid: true}
		})
		users.add(u)
		svc := testLoginService(users, &fakeLoginTokenStore{}, fixedNow)

		res, err := svc.LoginWithTOTP(context.Background(), temp, validCode, "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionTOTPLocked || res.RetryAfter != 45*time.Second {
			t.Fatalf("result = %+v, want totp_locked with 45s retry", res)
		}
		if res.Audit == nil || res.Audit.Action != db.Audit2FAFailed || res.Audit.Details["reason"] != "locked" {
			t.Fatalf("audit = %+v, want Audit2FAFailed locked", res.Audit)
		}
	})

	t.Run("invalid TOTP code increments counter and audits invalid_code", func(t *testing.T) {
		users := newFakeLoginUserStore()
		u, temp := makeUser(nil)
		users.add(u)
		svc := testLoginService(users, &fakeLoginTokenStore{}, fixedNow)

		res, err := svc.LoginWithTOTP(context.Background(), temp, "000000", "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionTOTPInvalidCode {
			t.Fatalf("result = %+v, want totp_invalid_code", res)
		}
		if len(users.incrementedTOTP) != 1 {
			t.Fatalf("incrementedTOTP = %v, want 1", users.incrementedTOTP)
		}
		if res.Audit == nil || res.Audit.Action != db.Audit2FAFailed || res.Audit.Details["reason"] != "invalid_code" {
			t.Fatalf("audit = %+v, want Audit2FAFailed invalid_code", res.Audit)
		}
	})

	t.Run("invalid TOTP code that locks returns totp_locked with TOTPLockDuration", func(t *testing.T) {
		users := newFakeLoginUserStore()
		users.incrementTOTPLocked = true
		u, temp := makeUser(nil)
		users.add(u)
		svc := testLoginService(users, &fakeLoginTokenStore{}, fixedNow)

		res, err := svc.LoginWithTOTP(context.Background(), temp, "000000", "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionTOTPLocked || res.RetryAfter != TOTPLockDuration {
			t.Fatalf("result = %+v, want totp_locked with %v", res, TOTPLockDuration)
		}
		if res.Audit == nil || res.Audit.Action != db.Audit2FAFailed || res.Audit.Details["reason"] != "invalid_code" {
			t.Fatalf("audit = %+v, want Audit2FAFailed invalid_code", res.Audit)
		}
	})

	t.Run("unreadable TOTP secret rejects non-backup code with totp_secret_unreadable", func(t *testing.T) {
		users := newFakeLoginUserStore()
		u, temp := makeUser(func(u *db.User) { u.TotpSecretEnc = "broken-ciphertext" })
		users.add(u)
		svc := testLoginService(users, &fakeLoginTokenStore{}, fixedNow)

		res, err := svc.LoginWithTOTP(context.Background(), temp, validCode, "UA")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionTOTPSecretUnreadable {
			t.Fatalf("result = %+v, want totp_secret_unreadable", res)
		}
		if res.Audit == nil || res.Audit.Action != db.Audit2FAFailed || res.Audit.Details["reason"] != "secret_unreadable" {
			t.Fatalf("audit = %+v, want Audit2FAFailed secret_unreadable", res.Audit)
		}
	})

	t.Run("decidePostAuth rejects disabled user directly", func(t *testing.T) {
		svc := testLoginService(newFakeLoginUserStore(), &fakeLoginTokenStore{}, fixedNow)
		called := false
		res, err := svc.decidePostAuth(context.Background(), &db.User{ID: "u1", Active: false}, true, "UA", func() {
			called = true
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Outcome != LoginOutcomeRejected || res.Rejection != RejectionUserDisabled || called {
			t.Fatalf("result = %+v, onActive called = %v, want user_disabled without calling onActive", res, called)
		}
	})
}
