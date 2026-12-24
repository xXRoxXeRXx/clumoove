package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	"backend/internal/auth"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/totp2fa"
)

const (
	totpMaxAttempts  = 5
	totpLockDuration = 15 * time.Minute
)

// TOTPVerifyRequest is the body for POST /api/auth/totp (login second factor).
type TOTPVerifyRequest struct {
	TempSession string `json:"temp_session"`
	Code        string `json:"code"`
}

// handleTOTP verifies the second factor during login and, on success, issues
// the access + refresh tokens. Accepts either a TOTP code or a single-use
// backup code. Enforces the failed-attempt lockout.
func (api *accountAPI) handleTOTP(w http.ResponseWriter, r *http.Request) {
	if !api.rateLimiter.Allow(r.Context(), "totp", api.clientIP(r), totpRateLimit, totpRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	var req TOTPVerifyRequest
	if !decodeJSONBody(w, r, &req, authJSONBodyLimit) {
		return
	}

	req.Code = sanitizeCode(req.Code)
	if req.TempSession == "" || req.Code == "" {
		writeError(w, http.StatusBadRequest, ErrTotpCodeRequired)
		return
	}

	claims, err := auth.Validate2FATempToken(req.TempSession, api.jwtSecret)
	if err != nil {
		writeError(w, http.StatusUnauthorized, ErrTotpSessionInvalid)
		return
	}

	u, err := api.users.GetUserByIDContext(r.Context(), claims.UserID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusUnauthorized, ErrTotpSessionInvalid)
		return
	}
	if err != nil {
		api.logf(r, "handleTOTP: failed to load user %s: %v\n", claims.UserID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	// The account may have been suspended or its credentials changed while the
	// second factor was pending.
	if !u.Active {
		writeError(w, http.StatusForbidden, ErrUserDisabled)
		return
	}
	if claims.TokenVersion != u.TokenVersion {
		writeError(w, http.StatusUnauthorized, ErrTotpSessionInvalid)
		return
	}
	if !u.TotpEnabled {
		writeError(w, http.StatusUnauthorized, ErrTotpNotEnabled)
		return
	}

	verified, outcome := api.verifySecondFactor(w, r, u, req.Code, "handleTOTP", http.StatusUnauthorized)
	if !verified {
		api.auditSecondFactorFailure(r, u.ID, "login", outcome)
		return
	}
	api.writeAudit(r, db.Audit2FAVerified, u.ID, u.ID, map[string]interface{}{"method": outcome})

	// Account state can change while a 2FA session is pending, so never mint an
	// access token for an account that now requires a password rotation.
	if u.MustChangePassword {
		mustToken, err := auth.GenerateMustChangePasswordToken(u, api.jwtSecret)
		if err != nil {
			api.logf(r, "handleTOTP: failed to generate must-change token for user %s: %v", u.ID, err)
			writeError(w, http.StatusInternalServerError, ErrInternalError)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]interface{}{
			"must_change_password": true,
			"temp_session":         mustToken,
		})
		return
	}

	api.issueTokens(w, r, u)
}

// TOTPSetupResponse is returned by GET /api/auth/2fa/setup.
type TOTPSetupResponse struct {
	OtpauthURI string `json:"otpauth_uri"`
	QRPNG      string `json:"qr_png"`
	Secret     string `json:"secret"`
}

// handle2FASetup generates a new TOTP secret + QR, stores the encrypted secret
// (still disabled — acceptance criterion 1), and returns the provisioning data.
func (api *accountAPI) handle2FASetup(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}

	// Load the user to obtain the email for the otpauth account name.
	u, err := api.users.GetUserByIDContext(r.Context(), userID)
	if err != nil {
		api.logf(r, "handle2FASetup: failed to load user %s: %v\n", userID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	// Do not allow re-provisioning while 2FA is already active: that would reset
	// the secret and clear backup codes without a password check, defeating the
	// password gate on /api/auth/2fa/disable (session-theft protection).
	if u.TotpEnabled {
		writeError(w, http.StatusConflict, ErrTotpAlreadyEnabled)
		return
	}

	secret, otpauthURI, qrPNG, err := totp2fa.GenerateProvisioning(u.Email)
	if err != nil {
		api.logf(r, "handle2FASetup: failed to generate provisioning for user %s: %v\n", userID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	encrypted, err := crypto.EncryptWithDomain(secret, api.encryptionKey, crypto.DomainTOTPSecret)
	if err != nil {
		api.logf(r, "handle2FASetup: failed to encrypt secret for user %s: %v\n", userID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	ok, err := api.users.SetUserTOTPSecretContext(r.Context(), userID, encrypted)
	if err != nil {
		api.logf(r, "handle2FASetup: failed to store secret for user %s: %v\n", userID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !ok {
		writeError(w, http.StatusConflict, ErrTotpAlreadyEnabled)
		return
	}

	writeJSON(w, http.StatusOK, TOTPSetupResponse{
		OtpauthURI: otpauthURI,
		QRPNG:      qrPNG,
		Secret:     secret,
	})
}

// TOTPEnableRequest is the body for POST /api/auth/2fa/enable.
type TOTPEnableRequest struct {
	Code string `json:"code"`
}

// handle2FAEnable verifies the first code, enables 2FA, generates backup codes,
// and returns the plaintext codes exactly once.
func (api *accountAPI) handle2FAEnable(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}

	var req TOTPEnableRequest
	if !decodeJSONBody(w, r, &req, authJSONBodyLimit) {
		return
	}
	req.Code = sanitizeCode(req.Code)
	if req.Code == "" {
		writeError(w, http.StatusBadRequest, ErrTotpCodeRequired)
		return
	}

	u, err := api.users.GetUserByIDContext(r.Context(), userID)
	if err != nil {
		api.logf(r, "handle2FAEnable: failed to load user %s: %v\n", userID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if u.TotpEnabled {
		writeError(w, http.StatusConflict, ErrTotpAlreadyEnabled)
		return
	}
	if u.TotpSecretEnc == "" {
		writeError(w, http.StatusBadRequest, ErrTotpNoPendingSetup)
		return
	}

	secret, err := crypto.DecryptWithDomain(u.TotpSecretEnc, api.encryptionKey, crypto.DomainTOTPSecret)
	if err != nil {
		api.logf(r, "handle2FAEnable: failed to decrypt secret for user %s: %v\n", userID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	step, valid := totp2fa.MatchStep(secret, req.Code, time.Now())
	if !valid {
		writeError(w, http.StatusBadRequest, ErrTotpInvalidCode)
		return
	}

	plainCodes, hashes, err := totp2fa.GenerateBackupCodes()
	if err != nil {
		api.logf(r, "handle2FAEnable: failed to generate backup codes for user %s: %v\n", userID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	ok, err := api.users.EnableUserTOTPContext(r.Context(), userID, u.TotpSecretEnc, db.StringArray(hashes))
	if err != nil {
		api.logf(r, "handle2FAEnable: failed to enable 2FA for user %s: %v\n", userID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !ok {
		latest, lerr := api.users.GetUserByIDContext(r.Context(), userID)
		if lerr != nil {
			api.logf(r, "handle2FAEnable: failed to triage !ok for user %s: %v\n", userID, lerr)
			writeError(w, http.StatusInternalServerError, ErrInternalError)
			return
		}
		if latest.TotpEnabled {
			writeError(w, http.StatusConflict, ErrTotpAlreadyEnabled)
			return
		}
		writeError(w, http.StatusConflict, ErrTotpNoPendingSetup)
		return
	}

	// 2FA is already active; failing here would hide the one-time backup codes.
	if _, err := api.users.ConsumeTOTPStep(r.Context(), userID, step); err != nil {
		api.logf(r, "handle2FAEnable: failed to record used code for user %s: %v\n", userID, err)
	}

	api.writeAudit(r, db.Audit2FAEnabled, userID, userID, nil)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success":      true,
		"backup_codes": plainCodes,
	})
}

// TOTPDisableRequest is the body for POST /api/auth/2fa/disable.
type TOTPDisableRequest struct {
	Code string `json:"code"`
}

// handle2FADisable disables 2FA, requiring a valid 2FA TOTP code or backup code.
func (api *accountAPI) handle2FADisable(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}

	var req TOTPDisableRequest
	if !decodeJSONBody(w, r, &req, authJSONBodyLimit) {
		return
	}
	req.Code = sanitizeCode(req.Code)
	if req.Code == "" {
		writeError(w, http.StatusBadRequest, ErrTotpCodeRequired)
		return
	}

	u, err := api.users.GetUserByIDContext(r.Context(), userID)
	if err != nil {
		api.logf(r, "handle2FADisable: failed to load user %s: %v\n", userID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !u.TotpEnabled {
		writeError(w, http.StatusBadRequest, ErrTotpNotEnabled)
		return
	}

	if verified, outcome := api.verifySecondFactor(w, r, u, req.Code, "handle2FADisable", http.StatusBadRequest); !verified {
		api.auditSecondFactorFailure(r, u.ID, "disable", outcome)
		return
	}

	if err := api.users.DisableUserTOTP(userID); err != nil {
		api.logf(r, "handle2FADisable: failed to disable 2FA for user %s: %v\n", userID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	api.writeAudit(r, db.Audit2FADisabled, userID, userID, nil)

	// The change invalidated every issued access token, including the caller's own.
	// 2FA is already off, so without a new one the client has to refresh its session.
	resp := map[string]interface{}{"success": true}
	if updated, err := api.users.GetUserByIDContext(r.Context(), userID); err != nil {
		api.logf(r, "handle2FADisable: failed to reload user %s: %v\n", userID, err)
	} else if accessToken, err := auth.GenerateAccessToken(updated, api.jwtSecret); err != nil {
		api.logf(r, "handle2FADisable: failed to generate access token for user %s: %v\n", userID, err)
	} else {
		resp["access_token"] = accessToken
	}
	writeJSON(w, http.StatusOK, resp)
}

// handle2FAStatus reports whether 2FA is currently enabled.
func (api *accountAPI) handle2FAStatus(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}

	u, err := api.users.GetUserByIDContext(r.Context(), userID)
	if err != nil {
		api.logf(r, "handle2FAStatus: failed to load user %s: %v\n", userID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"totp_enabled": u.TotpEnabled})
}

// auditSecondFactorFailure records a rejected second factor. An empty reason
// means an internal error prevented the check, which is not a failed attempt.
func (api *accountAPI) auditSecondFactorFailure(r *http.Request, userID, operation, reason string) {
	if reason == "" {
		return
	}
	api.writeAudit(r, db.Audit2FAFailed, userID, userID, map[string]interface{}{"operation": operation, "reason": reason})
}

// verifySecondFactor checks a TOTP code or single-use backup code for u and
// enforces the shared failed-attempt lockout. The lockout is checked before the
// code so a locked account leaks no attempt state via timing or responses. A
// wrong code counts toward the lockout and is rejected with invalidStatus; a
// valid TOTP code clears the counter. On failure the response has already been
// written and false is returned.
//
// If the TOTP secret cannot be decrypted, because ENCRYPTION_SECRET_KEY was
// replaced, only backup codes are accepted. Any other code still counts toward
// the lockout, but is answered with ErrTotpSecretUnreadable.
//
// For auditing, outcome names the method that matched ("totp" or "backup_code")
// or the reason for the rejection; it is empty when an internal error prevented
// the check.
func (api *accountAPI) verifySecondFactor(w http.ResponseWriter, r *http.Request, u *db.User, code, operation string, invalidStatus int) (verified bool, outcome string) {
	lockedUntil := u.TotpLockedUntil
	if lockedUntil.Valid && time.Now().Before(lockedUntil.Time) {
		retryAfter := int(time.Until(lockedUntil.Time).Seconds())
		if retryAfter < 1 {
			retryAfter = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return false, "locked"
	}

	rejection, rejectionReason := ErrTotpInvalidCode, "invalid_code"
	var step int64
	valid := false
	secret, err := api.totpSecret(u)
	if err != nil {
		api.logf(r, "%s: TOTP secret of user %s is unreadable, accepting backup codes only: %v\n", operation, u.ID, err)
		rejection, rejectionReason = ErrTotpSecretUnreadable, "secret_unreadable"
	} else {
		step, valid = totp2fa.MatchStep(secret, code, time.Now())
	}

	// Consuming the step rejects a replayed code and clears the failure counter.
	method := "totp"
	if valid {
		valid, err = api.users.ConsumeTOTPStep(r.Context(), u.ID, step)
		if err != nil {
			api.logf(r, "%s: failed to consume TOTP step for user %s: %v\n", operation, u.ID, err)
			writeError(w, http.StatusInternalServerError, ErrInternalError)
			return false, ""
		}
	} else {
		usedBackupCode, err := consumeTOTPBackupCode(r.Context(), api.users, u, code)
		if err != nil {
			api.logf(r, "%s: failed to consume backup code for user %s: %v\n", operation, u.ID, err)
			writeError(w, http.StatusInternalServerError, ErrInternalError)
			return false, ""
		}
		// A false result is either an invalid backup code or one another request
		// already consumed; intentionally account for both as authentication failures.
		valid = usedBackupCode
		method = "backup_code"
	}

	if !valid {
		locked, lerr := api.users.IncrementTOTPFailed(u.ID, totpMaxAttempts, totpLockDuration)
		if lerr != nil {
			api.logf(r, "%s: failed to increment attempts for user %s: %v\n", operation, u.ID, lerr)
			writeError(w, http.StatusInternalServerError, ErrInternalError)
			return false, rejectionReason
		}
		if locked {
			w.Header().Set("Retry-After", strconv.Itoa(int(totpLockDuration.Seconds())))
			writeError(w, http.StatusTooManyRequests, ErrRateLimited)
			return false, rejectionReason
		}
		writeError(w, invalidStatus, rejection)
		return false, rejectionReason
	}

	return true, method
}

// totpSecret returns the decrypted TOTP secret of u. A missing secret is an
// error, because codes for an empty secret can be computed by anyone.
func (api *accountAPI) totpSecret(u *db.User) (string, error) {
	secret, err := crypto.DecryptWithDomain(u.TotpSecretEnc, api.encryptionKey, crypto.DomainTOTPSecret)
	if err != nil {
		return "", err
	}
	if secret == "" {
		return "", errors.New("no TOTP secret stored")
	}
	return secret, nil
}

// signedInUserResponse is userResponse for the signed-in user. It also tells
// them when their authenticator app no longer works, so that they set up 2FA
// again before they run out of backup codes.
func (api *accountAPI) signedInUserResponse(u *db.User) map[string]interface{} {
	resp := userResponse(u)
	if u.TotpEnabled {
		if _, err := api.totpSecret(u); err != nil {
			resp["totp_setup_required"] = true
		}
	}
	return resp
}

// consumeTOTPBackupCode verifies a backup code against the user's loaded hashes
// and atomically removes its matching hash when it is still available.
func consumeTOTPBackupCode(ctx context.Context, users db.UserStore, user *db.User, code string) (bool, error) {
	if len(user.TotpBackupCodes) == 0 {
		return false, nil
	}

	index := totp2fa.VerifyBackupCode([]string(user.TotpBackupCodes), code)
	if index < 0 {
		return false, nil
	}

	return users.ConsumeTOTPBackupCode(ctx, user.ID, user.TotpBackupCodes[index])
}

// issueTokens mints a fresh access + refresh token pair for the given user,
// mirroring the token issuance in handleLogin.
func (api *accountAPI) issueTokens(w http.ResponseWriter, r *http.Request, u *db.User) {
	accessToken, ok := api.startSession(w, r, u)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"user":         api.signedInUserResponse(u),
		"access_token": accessToken,
	})
}

// startSession stores a new refresh session, sets its cookie and returns the
// matching access token. On failure the response has already been written.
func (api *accountAPI) startSession(w http.ResponseWriter, r *http.Request, u *db.User) (string, bool) {
	if ts, err := api.users.UpdateLastLoginAt(u.ID); err != nil {
		api.logf(r, "issueTokens: failed to update last_login_at for user %s: %v\n", u.ID, err)
	} else {
		u.LastLoginAt = &ts
	}

	accessToken, err := auth.GenerateAccessToken(u, api.jwtSecret)
	if err != nil {
		api.logf(r, "issueTokens: failed to generate access token for user %s: %v\n", u.ID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return "", false
	}

	refreshToken, err := auth.GenerateRefreshToken()
	if err != nil {
		api.logf(r, "issueTokens: failed to generate refresh token for user %s: %v\n", u.ID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return "", false
	}

	expiresAt := time.Now().Add(7 * 24 * time.Hour)
	tokenHash := hashToken(refreshToken)

	if err := api.tokens.StoreRefreshToken(r.Context(), tokenHash, u.ID, expiresAt, sessionUserAgent(r)); err != nil {
		api.logf(r, "issueTokens: failed to store refresh token for user %s: %v\n", u.ID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return "", false
	}

	auth.SetRefreshTokenCookie(w, refreshToken, expiresAt, api.secureCookies(r))
	return accessToken, true
}

// sanitizeCode strips spaces/dashes users often include when typing OTP/backup codes.
func sanitizeCode(code string) string {
	out := make([]rune, 0, len(code))
	for _, c := range code {
		if c == ' ' || c == '-' {
			continue
		}
		out = append(out, c)
	}
	return string(out)
}
