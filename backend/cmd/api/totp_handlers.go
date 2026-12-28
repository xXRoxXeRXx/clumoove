package main

import (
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
	totpMaxAttempts  = auth.TOTPMaxAttempts
	totpLockDuration = auth.TOTPLockDuration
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

	res, err := api.loginService(r).LoginWithTOTP(r.Context(), req.TempSession, req.Code, sessionUserAgent(r))
	api.writeLoginResult(w, r, res, err, "handleTOTP")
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
	claims, ok := r.Context().Value(auth.ClaimsKey).(*auth.Claims)
	if !ok || claims == nil || claims.UserID == "" {
		writeError(w, http.StatusUnauthorized, ErrUnauthorized)
		return
	}
	userID := claims.UserID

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

	// A credential change since the caller was authenticated has revoked them.
	newVersion, err := api.users.DisableUserTOTP(userID, claims.TokenVersion)
	if errors.Is(err, db.ErrCredentialsChanged) {
		writeError(w, http.StatusUnauthorized, ErrUnauthorized)
		return
	}
	if err != nil {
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
	} else if updated.TokenVersion != newVersion {
		// A later credential change has revoked the caller, who must not get a token
		// for the newer version.
		api.logf(r, "handle2FADisable: credentials of user %s changed concurrently, no access token issued\n", userID)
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

// verifySecondFactor delegates second-factor verification to auth.LoginService
// and translates any failure into an HTTP response. On failure the response has
// already been written and false is returned.
func (api *accountAPI) verifySecondFactor(w http.ResponseWriter, r *http.Request, u *db.User, code, operation string, invalidStatus int) (verified bool, outcome string) {
	sf, err := api.loginService(r).VerifySecondFactor(r.Context(), u, code)
	if sf.Verified {
		return true, sf.Method
	}
	if err != nil {
		api.logf(r, "%s: %v\n", operation, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return false, sf.AuditReason
	}
	switch sf.Rejection {
	case auth.RejectionTOTPLocked:
		retryAfter := int(sf.RetryAfter.Seconds())
		if retryAfter < 1 {
			retryAfter = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
	case auth.RejectionTOTPSecretUnreadable:
		writeError(w, invalidStatus, ErrTotpSecretUnreadable)
	default:
		writeError(w, invalidStatus, ErrTotpInvalidCode)
	}
	return false, sf.AuditReason
}

// totpSecret returns the decrypted TOTP secret of u.
func (api *accountAPI) totpSecret(u *db.User) (string, error) {
	return api.loginService(nil).TOTPSecret(u)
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
	session, err := api.loginService(r).StartSession(r.Context(), u, sessionUserAgent(r))
	switch {
	case errors.Is(err, db.ErrSessionUserDisabled):
		writeError(w, http.StatusForbidden, ErrUserDisabled)
		return "", false
	case errors.Is(err, db.ErrSessionCredentialsChanged):
		writeError(w, http.StatusUnauthorized, ErrUnauthorized)
		return "", false
	case err != nil:
		api.logf(r, "issueTokens: %v\n", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return "", false
	}

	auth.SetRefreshTokenCookie(w, session.RefreshToken, session.ExpiresAt, api.secureCookies(r))
	return session.AccessToken, true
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
