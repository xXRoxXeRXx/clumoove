package main

import (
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
)

// setupChangePassword2FATestDB returns a database of its own with the deployed
// schema.
func setupChangePassword2FATestDB(t *testing.T) *sql.DB {
	t.Helper()
	database, err := db.InitDB(dbtest.New(t), db.DefaultMaxConns)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func createChangePasswordTestUser(t *testing.T, database *sql.DB, totpEnabled bool) *db.User {
	t.Helper()
	hash, err := auth.HashPassword("initial-password-123")
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	var u db.User
	email := "chpw-2fa-" + generateRandomString(12) + "@example.test"
	err = database.QueryRow(
		`INSERT INTO users (email, password_hash, display_name, role, active, must_change_password, totp_enabled)
		 VALUES ($1, $2, $3, 'USER', TRUE, TRUE, $4)
		 RETURNING id, email`,
		email, hash, "Test User", totpEnabled,
	).Scan(&u.ID, &u.Email)
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = database.Exec(`DELETE FROM users WHERE id = $1`, u.ID)
	})
	return &u
}

func changePasswordRequest(t *testing.T, s *APIServer, userID string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"new_password":"BrandNewPassword-456","confirm_password":"BrandNewPassword-456"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/change-password", strings.NewReader(body))
	claims := &auth.Claims{UserID: userID, MustChangePassword: true}
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	rec := httptest.NewRecorder()
	s.accounts().handleChangePassword(rec, req)
	return rec
}

func TestHandleChangePassword_MustChange_With2FA_RequiresTOTP(t *testing.T) {
	database := setupChangePassword2FATestDB(t)
	defer database.Close()

	s := &APIServer{db: database, jwtSecret: "test-jwt-secret-at-least-32-bytes-long!!", rateLimiter: allowRateLimiter{}}
	user := createChangePasswordTestUser(t, database, true)

	rec := changePasswordRequest(t, s, user.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if resp["totp_required"] != true {
		t.Errorf("expected totp_required=true, got %v", resp["totp_required"])
	}
	temp, _ := resp["temp_session"].(string)
	if temp == "" {
		t.Errorf("expected non-empty temp_session")
	}
	if _, ok := resp["access_token"]; ok {
		t.Errorf("expected NO access_token in 2FA response, got %v", resp["access_token"])
	}

	claims, err := auth.Validate2FATempToken(temp, s.jwtSecret)
	if err != nil {
		t.Fatalf("temp_session is not a valid 2FA temp token: %v", err)
	}
	if claims.MustChangePassword {
		t.Errorf("2FA temp token must not carry a stale must_change_password flag")
	}
}

func TestHandleChangePassword_MustChange_ReusingOriginalTokenAfterRotationIsRejected(t *testing.T) {
	database := setupChangePassword2FATestDB(t)
	defer database.Close()

	s := &APIServer{db: database, jwtSecret: "test-jwt-secret-at-least-32-bytes-long!!", rateLimiter: allowRateLimiter{}}
	user := createChangePasswordTestUser(t, database, true)

	// Issue the original must-change temporary token as login would do.
	mustChangeToken, err := auth.GenerateMustChangePasswordToken(user, s.jwtSecret)
	if err != nil {
		t.Fatalf("generate must-change token: %v", err)
	}

	// 1. Password change succeeds using the temporary token.
	changeReq := httptest.NewRequest(http.MethodPost, "/api/auth/change-password", strings.NewReader(`{"new_password":"BrandNewPassword-456","confirm_password":"BrandNewPassword-456"}`))
	changeReq.Header.Set("Authorization", "Bearer "+mustChangeToken)
	changeRec := httptest.NewRecorder()
	auth.AuthMiddlewareAllowMustChange(s.db, s.jwtSecret)(http.HandlerFunc(s.accounts().handleChangePassword)).ServeHTTP(changeRec, changeReq)
	if changeRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from change-password, got %d: %s", changeRec.Code, changeRec.Body.String())
	}

	// 2. Caller attempts to present the original must-change token to a protected route (e.g. handleMe).
	// Because 2FA has not been completed, this token must NOT grant access.
	meReq := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+mustChangeToken)
	meRec := httptest.NewRecorder()
	auth.AuthMiddleware(s.db, s.jwtSecret)(http.HandlerFunc(s.accounts().handleMe)).ServeHTTP(meRec, meReq)

	if meRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when reusing original must-change token on protected route, got %d: %s", meRec.Code, meRec.Body.String())
	}
}

func TestHandle2FADisable_WithBackupCode(t *testing.T) {
	database := setupChangePassword2FATestDB(t)
	defer database.Close()

	const encryptionKey = "test-encryption-key"
	s := &APIServer{db: database, encryptionKey: encryptionKey}
	user := createChangePasswordTestUser(t, database, false)
	secret, err := crypto.EncryptWithDomain("JBSWY3DPEHPK3PXP", encryptionKey, crypto.DomainTOTPSecret)
	if err != nil {
		t.Fatalf("encrypt TOTP secret: %v", err)
	}
	backupCodes, hashes, err := totp2fa.GenerateBackupCodes()
	if err != nil {
		t.Fatalf("generate backup codes: %v", err)
	}
	if ok, err := db.NewUserStore(database).SetUserTOTPSecretContext(context.Background(), user.ID, secret); err != nil || !ok {
		t.Fatalf("store TOTP secret: ok=%v err=%v", ok, err)
	}
	if ok, err := db.NewUserStore(database).EnableUserTOTPContext(context.Background(), user.ID, secret, db.StringArray(hashes)); err != nil || !ok {
		t.Fatalf("enable TOTP: ok=%v err=%v", ok, err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/auth/2fa/disable", strings.NewReader(`{"code":"`+backupCodes[0]+`"}`))
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: user.ID}))
	rec := httptest.NewRecorder()
	s.accounts().handle2FADisable(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, err := db.NewUserStore(database).GetUserByIDContext(context.Background(), user.ID)
	if err != nil {
		t.Fatalf("load updated user: %v", err)
	}
	if updated.TotpEnabled || len(updated.TotpBackupCodes) != 0 {
		t.Fatalf("expected 2FA and all backup-code hashes to be cleared, got enabled=%v codes=%d", updated.TotpEnabled, len(updated.TotpBackupCodes))
	}
}

func TestSuspensionRevokesRefreshTokensAndBlocksRefresh(t *testing.T) {
	database := setupChangePassword2FATestDB(t)
	defer database.Close()

	s := &APIServer{db: database, jwtSecret: "test-jwt-secret-at-least-32-bytes-long!!", rateLimiter: allowRateLimiter{}}
	user := createChangePasswordTestUser(t, database, false)
	refreshToken := "refresh-token-that-must-be-revoked"
	if err := db.NewAuthTokenStore(database).StoreRefreshToken(context.Background(), hashToken(refreshToken), user.ID, user.TokenVersion, time.Now().Add(time.Hour), "test-agent"); err != nil {
		t.Fatalf("store refresh token: %v", err)
	}

	if _, err := db.NewUserStore(database).SuspendUser(user.ID); err != nil {
		t.Fatalf("suspend user: %v", err)
	}

	var tokens int
	if err := database.QueryRow(`SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, user.ID).Scan(&tokens); err != nil {
		t.Fatalf("count refresh tokens: %v", err)
	}
	if tokens != 0 {
		t.Fatalf("suspension left %d refresh tokens", tokens)
	}

	// Simulate a stale token that was read before the suspension transaction
	// committed. Refresh must still refuse it after checking users.active.
	// The store itself refuses to create one, so insert it directly.
	if _, err := database.Exec(`INSERT INTO refresh_tokens (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`, hashToken(refreshToken), user.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("store stale refresh token: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/refresh", nil)
	req.Header.Set("Origin", "http://localhost:5173")
	req.AddCookie(&http.Cookie{Name: "refresh_token", Value: refreshToken})
	rec := httptest.NewRecorder()
	s.accounts().handleRefresh(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected suspended user refresh to return 403, got %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		ErrorCode string `json:"error_code"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if body.ErrorCode != string(ErrUserDisabled) {
		t.Fatalf("error_code = %q, want %q", body.ErrorCode, ErrUserDisabled)
	}

	var clearedCookie *http.Cookie
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == "refresh_token" {
			clearedCookie = cookie
			break
		}
	}
	if clearedCookie == nil || clearedCookie.Value != "" || clearedCookie.MaxAge >= 0 {
		t.Fatalf("refresh cookie was not cleared: %#v", clearedCookie)
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, user.ID).Scan(&tokens); err != nil {
		t.Fatalf("count residual refresh tokens: %v", err)
	}
	if tokens != 0 {
		t.Fatalf("inactive refresh cleanup left %d refresh tokens", tokens)
	}
}

func TestHandleChangePassword_MustChange_No2FA_ReturnsAccessToken(t *testing.T) {
	database := setupChangePassword2FATestDB(t)
	defer database.Close()

	s := &APIServer{db: database, jwtSecret: "test-jwt-secret-at-least-32-bytes-long!!", rateLimiter: allowRateLimiter{}}
	user := createChangePasswordTestUser(t, database, false)

	rec := changePasswordRequest(t, s, user.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if _, ok := resp["success"]; ok {
		t.Errorf("expected no success field, got %v", resp["success"])
	}
	token, _ := resp["access_token"].(string)
	if token == "" {
		t.Errorf("expected non-empty access_token")
	}
	if _, ok := resp["user"]; !ok {
		t.Errorf("expected user in response")
	}
	if _, ok := resp["totp_required"]; ok {
		t.Errorf("did not expect totp_required for a non-2FA account")
	}
}

// A password reset that commits while the old password is being checked must not
// leave the login with a session.
func TestLoginRacingPasswordResetGetsNoSession(t *testing.T) {
	database := setupChangePassword2FATestDB(t)
	user := createChangePasswordTestUser(t, database, false)
	// The fixture forces a password change, which would end the login before a session.
	if _, err := database.Exec(`UPDATE users SET must_change_password = FALSE WHERE id = $1`, user.ID); err != nil {
		t.Fatalf("clear forced password change: %v", err)
	}
	tokens := db.NewAuthTokenStore(database)
	if err := tokens.CreatePasswordResetToken("reset-hash", user.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("create reset token: %v", err)
	}

	svc := auth.NewLoginService(auth.LoginConfig{
		Users:     db.NewUserStore(database),
		Tokens:    tokens,
		JWTSecret: "test-jwt-secret-at-least-32-bytes-long!!",
		CheckPassword: func(password, hash string) bool {
			if _, err := tokens.ClaimPasswordResetToken(context.Background(), "reset-hash", "new-hash"); err != nil {
				t.Fatalf("reset password: %v", err)
			}
			return auth.CheckPasswordHash(password, hash)
		},
	})
	res, err := svc.LoginWithPassword(context.Background(), user.Email, "initial-password-123", "test-agent")
	if err != nil || res.Outcome != auth.LoginOutcomeRejected || res.Rejection != auth.RejectionInvalidCredentials {
		t.Fatalf("login = %+v, err = %v, want invalid_credentials", res, err)
	}

	var sessions int
	if err := database.QueryRow(`SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, user.ID).Scan(&sessions); err != nil {
		t.Fatalf("count refresh tokens: %v", err)
	}
	if sessions != 0 {
		t.Fatalf("login left %d sessions after the reset", sessions)
	}
}
