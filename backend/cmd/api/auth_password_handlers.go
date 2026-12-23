package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"os"
	"strconv"
	"strings"
	"time"

	"backend/internal/auth"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/email"
)

// handleSMTPFeatureAvailable reports whether instance SMTP is configured.
// Password reset and email change both depend on outbound email, so their
// availability endpoints share this handler.
func (api *accountAPI) handleSMTPFeatureAvailable(w http.ResponseWriter, r *http.Request) {
	available, err := api.settings.IsInstanceSMTPConfigured()
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"available": available})
}

// passwordResetSendTimeout bounds the detached password-reset delivery.
const passwordResetSendTimeout = time.Minute

// emailChangedSendTimeout bounds the detached email-changed notification.
const emailChangedSendTimeout = time.Minute

// An email change mails an address the account has not proven to own, so requests
// are limited per account and per recipient in addition to the per-IP limit.
const (
	emailChangeUserLimit      = 5
	emailChangeRecipientLimit = 3
	emailChangeMailWindow     = time.Hour
)

func (api *accountAPI) instanceSMTPConfig() (email.SMTPConfig, error) {
	settings, err := api.settings.GetInstanceSMTPSettings()
	if err != nil {
		return email.SMTPConfig{}, err
	}
	password, err := crypto.DecryptWithDomain(settings.SMTPPasswordEnc, api.encryptionKey, crypto.DomainSMTPPassword)
	if err != nil {
		return email.SMTPConfig{}, err
	}
	return email.SMTPConfig{Host: settings.SMTPHost, Port: strconv.Itoa(settings.SMTPPort), Username: settings.SMTPUsername, Password: password, FromEmail: settings.SMTPFromEmail, FromName: settings.SMTPFromName, Encryption: settings.SMTPEncryption}, nil
}

func (api *accountAPI) handleForgotPassword(w http.ResponseWriter, r *http.Request) {
	ip := api.clientIP(r)
	if !api.rateLimiter.Allow(r.Context(), "forgot-password", ip, 3, 1*time.Minute) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	var req struct {
		Email string `json:"email"`
	}
	if !decodeJSONBodySilent(r, &req, authJSONBodyLimit) {
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
		return
	}

	req.Email = strings.TrimSpace(strings.ToLower(req.Email))
	if req.Email == "" {
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
		return
	}

	// Everything that depends on whether the account exists runs after the
	// response, so response time does not reveal registered addresses. The
	// detached context keeps the request's logger but not its cancellation.
	background := r.WithContext(context.WithoutCancel(r.Context()))
	go api.sendPasswordReset(background, req.Email)

	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

// sendPasswordReset creates and mails a reset token when the address belongs to
// an account. It loads the mailer credentials itself so that no plaintext secret
// is handed to the goroutine it runs in.
func (api *accountAPI) sendPasswordReset(r *http.Request, address string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			api.logf(r, "sendPasswordReset: panic recovered\n")
		}
	}()
	ctx, cancel := context.WithTimeout(r.Context(), passwordResetSendTimeout)
	defer cancel()

	smtpCfg, smtpErr := api.instanceSMTPConfig()
	u, err := api.users.GetUserByEmail(ctx, address)
	if err != nil {
		reason := "no_such_user"
		if !errors.Is(err, sql.ErrNoRows) {
			reason = "lookup_failed"
			api.logf(r, "sendPasswordReset: error fetching user: %v\n", err)
		}
		api.writeAudit(r, db.AuditPasswordResetRequested, auditableEmail(address), "", map[string]interface{}{"reason": reason})
		return
	}
	// Recorded even when no mail can be sent: the request itself is the event.
	api.writeAudit(r, db.AuditPasswordResetRequested, address, u.ID, nil)
	if smtpErr != nil {
		api.logf(r, "sendPasswordReset: SMTP not configured, skipping\n")
		return
	}

	rawToken := generateRandomString(32)
	if rawToken == "" {
		api.logf(r, "sendPasswordReset: failed to generate token\n")
		return
	}
	if err := api.tokens.CreatePasswordResetToken(hashToken(rawToken), u.ID, time.Now().Add(4*time.Hour)); err != nil {
		api.logf(r, "sendPasswordReset: error storing token: %v\n", err)
		return
	}

	frontendURL := os.Getenv("FRONTEND_URL")
	if frontendURL == "" {
		frontendURL = "http://localhost:5173"
	}
	resetURL := fmt.Sprintf("%s/?reset-token=%s", strings.TrimRight(frontendURL, "/"), rawToken)

	htmlBody := email.BuildPasswordResetEmailLocalized(resetURL, u.Language)
	if err := email.SendMailContext(ctx, smtpCfg, u.Email, email.PasswordResetSubject(u.Language), htmlBody); err != nil {
		api.logf(r, "sendPasswordReset: error sending email: %v\n", err)
		return
	}

	emailHash := sha256.Sum256([]byte(address))
	api.infof(r, "sendPasswordReset: reset email sent (hash: %x)", emailHash[:8])
}

// maxAuditedEmailLength is the longest address SMTP can deliver to (RFC 5321).
const maxAuditedEmailLength = 254

// auditableEmail returns address if it is a plain, deliverable-length email
// address and "" otherwise, so that unauthenticated callers cannot store
// arbitrary text in the audit log.
func auditableEmail(address string) string {
	if len(address) > maxAuditedEmailLength {
		return ""
	}
	parsed, err := mail.ParseAddress(address)
	if err != nil || parsed.Address != address {
		return ""
	}
	return address
}

func (api *accountAPI) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	ip := api.clientIP(r)
	if !api.rateLimiter.Allow(r.Context(), "reset-password", ip, 10, 5*time.Minute) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	var req struct {
		Token       string `json:"token"`
		NewPassword string `json:"new_password"`
	}
	if !decodeJSONBody(w, r, &req, authJSONBodyLimit) {
		return
	}

	if req.Token == "" || req.NewPassword == "" {
		writeError(w, http.StatusBadRequest, ErrResetFieldsRequired)
		return
	}

	if !validatePasswordLength(w, req.NewPassword) {
		return
	}

	newHash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		api.logf(r, "handleResetPassword: error hashing password: %v\n", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	tokenHash := hashToken(req.Token)
	userID, err := api.tokens.ClaimPasswordResetToken(r.Context(), tokenHash, newHash)
	if err != nil {
		if err == sql.ErrNoRows {
			writeError(w, http.StatusBadRequest, ErrResetTokenInvalid)
			return
		}
		api.logf(r, "handleResetPassword: error claiming token: %v\n", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	api.writeAudit(r, db.AuditPasswordResetCompleted, userID, userID, nil)

	if err := api.users.ResetLoginFailed(userID); err != nil {
		api.logf(r, "handleResetPassword: failed to clear login lockout for user %s: %v\n", userID, err)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (api *accountAPI) handleChangeEmail(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}

	ip := api.clientIP(r)
	if !api.rateLimiter.Allow(r.Context(), "change-email", ip, 3, 1*time.Minute) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	var req struct {
		NewEmail string `json:"new_email"`
	}
	if !decodeJSONBody(w, r, &req, authJSONBodyLimit) {
		return
	}

	req.NewEmail = strings.TrimSpace(strings.ToLower(req.NewEmail))
	addr, err := mail.ParseAddress(req.NewEmail)
	if err != nil || addr.Address != req.NewEmail {
		writeError(w, http.StatusBadRequest, ErrEmailInvalid)
		return
	}
	req.NewEmail = addr.Address

	u, err := api.users.GetUserByIDContext(r.Context(), userID)
	if err != nil {
		api.logf(r, "handleChangeEmail: error fetching user: %v\n", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	if req.NewEmail == strings.ToLower(u.Email) {
		writeError(w, http.StatusBadRequest, ErrEmailUnchanged)
		return
	}

	existing, err := api.users.GetUserByEmail(r.Context(), req.NewEmail)
	if err != nil && err != sql.ErrNoRows {
		api.logf(r, "handleChangeEmail: error checking email: %v\n", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if err == nil && existing.ID != userID {
		writeError(w, http.StatusConflict, ErrEmailAlreadyExists)
		return
	}

	smtpCfg, smtpErr := api.instanceSMTPConfig()
	if smtpErr != nil {
		writeError(w, http.StatusBadRequest, ErrMailNotConfigured)
		return
	}

	// Checked before the token is stored, so a refused request leaves a pending
	// change intact. The account limit comes first: an exhausted account must not
	// use up the recipient's quota. The recipient is hashed to keep addresses out
	// of Redis keys.
	if !api.rateLimiter.Allow(r.Context(), "change-email-user", userID, emailChangeUserLimit, emailChangeMailWindow) ||
		!api.rateLimiter.Allow(r.Context(), "change-email-recipient", hashToken(req.NewEmail), emailChangeRecipientLimit, emailChangeMailWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	currentToken, newToken := generateRandomString(32), generateRandomString(32)
	if currentToken == "" || newToken == "" {
		api.logf(r, "handleChangeEmail: failed to generate token\n")
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	expiresAt := time.Now().Add(4 * time.Hour)

	if err := api.tokens.CreateEmailChangeToken(hashToken(currentToken), hashToken(newToken), userID, req.NewEmail, expiresAt); err != nil {
		api.logf(r, "handleChangeEmail: error storing token: %v\n", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	api.writeAudit(r, db.AuditEmailChangeRequested, userID, userID, map[string]interface{}{"old_email": u.Email, "new_email": req.NewEmail})

	frontendURL := os.Getenv("FRONTEND_URL")
	if frontendURL == "" {
		frontendURL = "http://localhost:5173"
	}
	// The new address goes first: it is the one a mail server may reject, and
	// then the current address gets no link that could never complete the change.
	for _, link := range []struct{ to, token string }{{req.NewEmail, newToken}, {u.Email, currentToken}} {
		confirmURL := fmt.Sprintf("%s/?email-change-token=%s", strings.TrimRight(frontendURL, "/"), link.token)
		htmlBody := email.BuildEmailChangeEmailLocalized(confirmURL, req.NewEmail, u.Language)
		if err := email.SendMail(smtpCfg, link.to, email.EmailChangeSubject(u.Language), htmlBody); err != nil {
			api.logf(r, "handleChangeEmail: error sending email: %v\n", err)
			writeError(w, http.StatusInternalServerError, ErrInternalError)
			return
		}
	}

	emailHash := sha256.Sum256([]byte(u.Email))
	api.infof(r, "handleChangeEmail: confirmation emails sent for account %x", emailHash[:8])
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (api *accountAPI) handleConfirmEmailChange(w http.ResponseWriter, r *http.Request) {
	ip := api.clientIP(r)
	if !api.rateLimiter.Allow(r.Context(), "confirm-email-change", ip, 10, 5*time.Minute) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	var req struct {
		Token string `json:"token"`
	}
	if !decodeJSONBody(w, r, &req, authJSONBodyLimit) {
		return
	}

	if req.Token == "" {
		writeError(w, http.StatusBadRequest, ErrEmailChangeTokenInvalid)
		return
	}

	tokenHash := hashToken(req.Token)
	change, err := api.tokens.ClaimEmailChangeToken(r.Context(), tokenHash)
	if err != nil {
		if errorsIsEmailTaken(err) {
			writeError(w, http.StatusConflict, ErrEmailAlreadyExists)
			return
		}
		if err == sql.ErrNoRows {
			writeError(w, http.StatusBadRequest, ErrEmailChangeTokenInvalid)
			return
		}
		api.logf(r, "handleConfirmEmailChange: error claiming token: %v\n", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !change.Completed {
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "completed": false})
		return
	}
	userID, newEmail := change.UserID, change.NewEmail
	api.writeAudit(r, db.AuditEmailChanged, userID, userID, map[string]interface{}{"new_email": newEmail})

	if err := api.tokens.DeleteAllRefreshTokensForUser(userID); err != nil {
		api.logf(r, "handleConfirmEmailChange: failed to revoke refresh tokens for user %s: %v\n", userID, err)
	}

	// The token is already consumed, so a slow mail server must not turn a
	// completed change into a gateway timeout.
	background := r.WithContext(context.WithoutCancel(r.Context()))
	go api.sendEmailChangedNotification(background, userID, newEmail)

	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "completed": true})
}

// sendEmailChangedNotification tells the new address about the completed change.
// It loads the mailer credentials itself so that no plaintext secret is handed
// to the goroutine it runs in.
func (api *accountAPI) sendEmailChangedNotification(r *http.Request, userID, newEmail string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			api.logf(r, "sendEmailChangedNotification: panic recovered\n")
		}
	}()
	ctx, cancel := context.WithTimeout(r.Context(), emailChangedSendTimeout)
	defer cancel()

	smtpCfg, err := api.instanceSMTPConfig()
	if err != nil {
		return
	}
	language := "en"
	if u, err := api.users.GetUserByIDContext(ctx, userID); err == nil {
		language = u.Language
	}
	htmlBody := email.BuildEmailChangedNotificationEmailLocalized(newEmail, language)
	if err := email.SendMailContext(ctx, smtpCfg, newEmail, email.EmailChangedSubject(language), htmlBody); err != nil {
		api.logf(r, "sendEmailChangedNotification: error sending notification to new email (user %s): %v\n", userID, err)
	}
}

func errorsIsEmailTaken(err error) bool {
	return errors.Is(err, db.ErrEmailTaken)
}
