package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"backend/internal/auth"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/dbtest"
	"backend/internal/totp2fa"

	"github.com/pquerna/otp/totp"
)

// setupReplacedSecretUser returns a 2FA user whose TOTP secret was encrypted
// with an ENCRYPTION_SECRET_KEY the API no longer has, and a valid backup code.
func setupReplacedSecretUser(t *testing.T, database *sql.DB, failedAttempts int) (*db.User, string) {
	t.Helper()
	user := setupTOTPVerificationUser(t, database, failedAttempts, nil)
	secret, err := crypto.EncryptWithDomain(totpVerificationTestSecret, "the-secret-before-it-was-replaced", crypto.DomainTOTPSecret)
	if err != nil {
		t.Fatal(err)
	}
	codes, hashes, err := totp2fa.GenerateBackupCodes()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE users SET totp_secret_enc = $1, totp_backup_codes = $2 WHERE id = $3`,
		secret, db.StringArray(hashes[:2]), user.ID); err != nil {
		t.Fatal(err)
	}
	return user, codes[0]
}

func TestTOTPEntryPointsAcceptBackupCodeAfterSecretWasReplaced(t *testing.T) {
	database := setupChangePassword2FATestDB(t)
	api := newTOTPVerificationAPI(database)
	for _, entry := range totpEntryPoints {
		t.Run(entry.name, func(t *testing.T) {
			user, backupCode := setupReplacedSecretUser(t, database, 3)

			rec := entry.call(t, api, user, backupCode)
			if rec.Code != entry.successStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, entry.successStatus, rec.Body)
			}
			if attempts, _ := totpAttemptState(t, database, user.ID); attempts != 0 {
				t.Fatalf("attempts = %d, want 0", attempts)
			}
			updated, err := api.users.GetUserByIDContext(context.Background(), user.ID)
			if err != nil {
				t.Fatal(err)
			}
			if entry.name == "disable" {
				if updated.TotpEnabled {
					t.Fatal("2FA is still enabled")
				}
				var body struct {
					AccessToken string `json:"access_token"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				claims, err := auth.ValidateToken(body.AccessToken, api.jwtSecret)
				if err != nil || updated.TokenVersion != user.TokenVersion+1 || claims.TokenVersion != updated.TokenVersion {
					t.Fatalf("the caller did not get a valid token for the new token version: %v", err)
				}
				return
			}
			if !updated.TotpEnabled || len(updated.TotpBackupCodes) != 1 {
				t.Fatalf("enabled = %v with %d backup codes, want 2FA on and one code used up", updated.TotpEnabled, len(updated.TotpBackupCodes))
			}
			assertAPIResponseError(t, entry.call(t, api, user, backupCode), entry.invalidStatus, ErrTotpSecretUnreadable, "reused backup code")
		})
	}
}

func TestTOTPEntryPointsRejectTOTPCodeWithoutReadableSecret(t *testing.T) {
	database := setupChangePassword2FATestDB(t)
	api := newTOTPVerificationAPI(database)
	for _, entry := range totpEntryPoints {
		for _, tc := range []struct {
			name, codeSecret string
			removeSecret     bool
		}{
			{name: "replaced", codeSecret: totpVerificationTestSecret},
			{name: "missing", codeSecret: "", removeSecret: true},
		} {
			t.Run(entry.name+" "+tc.name, func(t *testing.T) {
				user, _ := setupReplacedSecretUser(t, database, totpMaxAttempts-2)
				if tc.removeSecret {
					if _, err := database.Exec(`UPDATE users SET totp_secret_enc = NULL WHERE id = $1`, user.ID); err != nil {
						t.Fatal(err)
					}
				}
				code, err := totp.GenerateCode(tc.codeSecret, time.Now())
				if err != nil {
					t.Fatal(err)
				}

				assertAPIResponseError(t, entry.call(t, api, user, code), entry.invalidStatus, ErrTotpSecretUnreadable, "first attempt")
				if attempts, _ := totpAttemptState(t, database, user.ID); attempts != totpMaxAttempts-1 {
					t.Fatalf("attempts = %d, want %d", attempts, totpMaxAttempts-1)
				}
				assertAPIResponseError(t, entry.call(t, api, user, code), http.StatusTooManyRequests, ErrRateLimited, "last attempt")
				if _, lockedUntil := totpAttemptState(t, database, user.ID); !lockedUntil.Valid {
					t.Fatal("the account was not locked")
				}
			})
		}
	}
}

func TestReplacedSecretIsAuditedAndReported(t *testing.T) {
	secret, err := crypto.EncryptWithDomain(totpVerificationTestSecret, "the-secret-before-it-was-replaced", crypto.DomainTOTPSecret)
	if err != nil {
		t.Fatal(err)
	}
	validCode, err := totp.GenerateCode(totpVerificationTestSecret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	codes, hashes, err := totp2fa.GenerateBackupCodes()
	if err != nil {
		t.Fatal(err)
	}
	users := &auditUsers{fakeUserStore: newFakeUserStore()}
	user := &db.User{ID: "user-1", Email: "a@example.test", Active: true, MustChangePassword: true, TotpEnabled: true,
		TotpSecretEnc: secret, TotpBackupCodes: db.StringArray(hashes)}
	users.add(user)
	api, events := newAuditedAccountAPI(users, &auditTokens{}, &fakeSettingsStore{})
	session, err := auth.Generate2FATempToken(user, api.jwtSecret)
	if err != nil {
		t.Fatal(err)
	}
	login := func(code string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(TOTPVerifyRequest{TempSession: session, Code: code})
		return postAudited(api.handleTOTP, string(body), "")
	}
	failed := func(operation string) auditedEvent {
		return auditedEvent{db.Audit2FAFailed, "user-1", "user-1",
			map[string]interface{}{"operation": operation, "reason": "secret_unreadable"}}
	}

	assertAPIError(t, login(validCode), http.StatusUnauthorized, ErrTotpSecretUnreadable)
	assertAudited(t, events, failed("login"))
	assertAPIError(t, postAudited(api.handle2FADisable, `{"code":"`+validCode+`"}`, "user-1"), http.StatusBadRequest, ErrTotpSecretUnreadable)
	assertAudited(t, events, failed("disable"))
	if rec := login(codes[0]); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	assertAudited(t, events, auditedEvent{db.Audit2FAVerified, "user-1", "user-1", map[string]interface{}{"method": "backup_code"}})

	setupRequired := func() bool {
		var body map[string]interface{}
		if err := json.Unmarshal(postAudited(api.handleMe, "", "user-1").Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body["totp_setup_required"] == true
	}
	if !setupRequired() {
		t.Fatal("the user is not told to set up 2FA again")
	}
	if user.TotpSecretEnc, err = crypto.EncryptWithDomain(totpVerificationTestSecret, api.encryptionKey, crypto.DomainTOTPSecret); err != nil {
		t.Fatal(err)
	}
	if setupRequired() {
		t.Fatal("the user is told to set up 2FA again although the secret is readable")
	}
}

func TestResetTwoFactorCommand(t *testing.T) {
	dsn := dbtest.New(t)
	database, err := db.InitDB(dsn, db.DefaultMaxConns)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	user, _ := setupReplacedSecretUser(t, database, 0)
	other, _ := setupReplacedSecretUser(t, database, 0)
	for _, id := range []string{user.ID, other.ID} {
		if _, err := database.Exec(`INSERT INTO refresh_tokens (token_hash, user_id, expires_at) VALUES ($1::text, $1::text::uuid, CURRENT_TIMESTAMP + INTERVAL '1 day')`, id); err != nil {
			t.Fatal(err)
		}
	}
	run := func(email string) (int, string) {
		var out bytes.Buffer
		code := runCommand([]string{"reset-2fa", email}, func(name string) string {
			return map[string]string{"DATABASE_URL": dsn}[name]
		}, &out, &out)
		return code, out.String()
	}

	if code, out := run("nobody@example.test"); code != 1 {
		t.Fatalf("unknown account: exit code %d: %s", code, out)
	}
	if code, out := run(" " + strings.ToUpper(user.Email)); code != 0 {
		t.Fatalf("exit code %d: %s", code, out)
	}
	if code, out := run(user.Email); code != 1 {
		t.Fatalf("second reset: exit code %d: %s", code, out)
	}

	users := db.NewUserStore(database)
	updated, err := users.GetUserByIDContext(context.Background(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.TotpEnabled || updated.TotpSecretEnc != "" || len(updated.TotpBackupCodes) != 0 {
		t.Fatal("2FA was not reset")
	}
	// A session that survived could enrol its own authenticator.
	if updated.TokenVersion != user.TokenVersion+1 {
		t.Errorf("token version = %d, want %d", updated.TokenVersion, user.TokenVersion+1)
	}
	var sessions string
	if err := database.QueryRow(`SELECT string_agg(user_id::text, ',') FROM refresh_tokens`).Scan(&sessions); err != nil || sessions != other.ID {
		t.Errorf("sessions of %q are left, want only %q: %v", sessions, other.ID, err)
	}
	if untouched, err := users.GetUserByIDContext(context.Background(), other.ID); err != nil || !untouched.TotpEnabled {
		t.Fatalf("another account was changed: %v", err)
	}
	var entries int
	if err := database.QueryRow(`SELECT COUNT(*) FROM audit_log
		WHERE action = '2FA_DISABLED' AND user_id IS NULL AND target = $1 AND details->>'method' = 'server_command'`,
		user.ID).Scan(&entries); err != nil || entries != 1 {
		t.Fatalf("audit entries = %d, want 1: %v", entries, err)
	}
}

func TestRunCommandRefusesInvalidCalls(t *testing.T) {
	noEnv := func(string) string { return "" }
	for _, args := range [][]string{{"reset-2af", "a@example.test"}, {"reset-2fa"}, {"reset-2fa", "a@example.test", "b@example.test"}} {
		var out bytes.Buffer
		if code := runCommand(args, noEnv, &out, &out); code != 2 || !strings.Contains(out.String(), "Usage") {
			t.Errorf("%v: exit code %d, output %q", args, code, out.String())
		}
	}
	var out bytes.Buffer
	if code := runCommand([]string{"reset-2fa", "a@example.test"}, noEnv, &out, &out); code != 1 {
		t.Errorf("without DATABASE_URL: exit code %d", code)
	}
}
