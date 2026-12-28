package db

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type RefreshToken struct {
	TokenHash string    `json:"token_hash"`
	UserID    string    `json:"user_id"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

type InstanceSMTPSettings struct {
	SMTPHost        string    `json:"smtp_host"`
	SMTPPort        int       `json:"smtp_port"`
	SMTPUsername    string    `json:"smtp_username"`
	SMTPPasswordEnc string    `json:"-"`
	SMTPFromEmail   string    `json:"smtp_from_email"`
	SMTPFromName    string    `json:"smtp_from_name"`
	SMTPEncryption  string    `json:"smtp_encryption"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type PasswordResetToken struct {
	TokenHash string    `json:"token_hash"`
	UserID    string    `json:"user_id"`
	ExpiresAt time.Time `json:"expires_at"`
	Used      bool      `json:"used"`
	CreatedAt time.Time `json:"created_at"`
}

// EmailChangeConfirmation is the state of an email change after one of its two
// links was confirmed. Completed reports whether the account now uses NewEmail;
// otherwise the other address still has to confirm.
type EmailChangeConfirmation struct {
	UserID    string
	NewEmail  string
	Completed bool
}

var ErrEmailTaken = errors.New("email already taken")

func getSetting(db *sql.DB, key string) (string, error) {
	var val string
	query := `SELECT value FROM settings WHERE key = $1`
	err := db.QueryRow(query, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return val, err
}

func setSetting(db *sql.DB, key, value string) error {
	query := `
		INSERT INTO settings (key, value, updated_at)
		VALUES ($1, $2, CURRENT_TIMESTAMP)
		ON CONFLICT (key) DO UPDATE
		SET value = EXCLUDED.value, updated_at = CURRENT_TIMESTAMP
	`
	_, err := db.Exec(query, key, value)
	return err
}

var (
	// ErrSessionCredentialsChanged is returned when the account's credentials
	// changed, or the account was deleted, after they were checked for a login.
	ErrSessionCredentialsChanged = errors.New("account credentials changed during login")
	// ErrSessionUserDisabled is returned when the account was suspended during a login.
	ErrSessionUserDisabled = errors.New("account suspended during login")
)

// storeRefreshToken persists a renewable login session. The token itself is
// represented only by its hash; userAgent is display metadata.
//
// The row lock orders the insert against credential changes and suspensions:
// either they commit first and the check fails, or they wait and then delete the
// new session together with the others.
func storeRefreshToken(ctx context.Context, db *sql.DB, tokenHash string, userID string, tokenVersion int64, expiresAt time.Time, userAgent string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var active bool
	var currentVersion int64
	err = tx.QueryRowContext(ctx, `SELECT active, token_version FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(&active, &currentVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSessionCredentialsChanged
	}
	if err != nil {
		return err
	}
	// Checked first, so that a caller with outdated credentials does not learn
	// that the account is suspended.
	if currentVersion != tokenVersion {
		return ErrSessionCredentialsChanged
	}
	if !active {
		return ErrSessionUserDisabled
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO refresh_tokens (token_hash, user_id, user_agent, expires_at)
		VALUES ($1, $2, $3, $4)
	`, tokenHash, userID, userAgent, expiresAt); err != nil {
		return err
	}
	return tx.Commit()
}

// RefreshSession is safe to return to its owning user and never includes a token hash.
type RefreshSession struct {
	ID        string    `json:"id"`
	UserAgent string    `json:"user_agent"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

func listRefreshSessions(ctx context.Context, db *sql.DB, userID string) ([]RefreshSession, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, user_agent, created_at, expires_at
		FROM refresh_tokens
		WHERE user_id = $1 AND expires_at > NOW()
		ORDER BY created_at DESC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	sessions := make([]RefreshSession, 0)
	for rows.Next() {
		var session RefreshSession
		if err := rows.Scan(&session.ID, &session.UserAgent, &session.CreatedAt, &session.ExpiresAt); err != nil {
			return nil, err
		}
		sessions = append(sessions, session)
	}
	return sessions, rows.Err()
}

// deleteRefreshSessionForUser revokes one session without revealing whether a
// non-matching ID belongs to another account.
func deleteRefreshSessionForUser(ctx context.Context, db *sql.DB, sessionID, userID string) (bool, error) {
	result, err := db.ExecContext(ctx, `DELETE FROM refresh_tokens WHERE id = $1 AND user_id = $2`, sessionID, userID)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

func deleteRefreshToken(db *sql.DB, tokenHash string) error {
	query := `DELETE FROM refresh_tokens WHERE token_hash = $1`
	_, err := db.Exec(query, tokenHash)
	return err
}

func deleteAllRefreshTokensForUser(db *sql.DB, userID string) error {
	query := `DELETE FROM refresh_tokens WHERE user_id = $1`
	_, err := db.Exec(query, userID)
	return err
}

// getInstanceSMTPSettings returns the singleton mailer, including its encrypted password.
// Callers must never serialize SMTPPasswordEnc.
func getInstanceSMTPSettings(db *sql.DB) (*InstanceSMTPSettings, error) {
	query := `
		SELECT smtp_host, smtp_port, smtp_username, smtp_password_encrypted,
		       smtp_from_email, smtp_from_name, smtp_encryption, created_at, updated_at
		FROM instance_smtp_settings WHERE id = 1
	`
	var s InstanceSMTPSettings
	err := db.QueryRow(query).Scan(
		&s.SMTPHost, &s.SMTPPort, &s.SMTPUsername, &s.SMTPPasswordEnc,
		&s.SMTPFromEmail, &s.SMTPFromName, &s.SMTPEncryption, &s.CreatedAt, &s.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func upsertInstanceSMTPSettings(db *sql.DB, s *InstanceSMTPSettings) error {
	query := `
		INSERT INTO instance_smtp_settings (
			id, smtp_host, smtp_port, smtp_username, smtp_password_encrypted,
			smtp_from_email, smtp_from_name, smtp_encryption
		) VALUES (1, $1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO UPDATE SET
			smtp_host = EXCLUDED.smtp_host,
			smtp_port = EXCLUDED.smtp_port,
			smtp_username = EXCLUDED.smtp_username,
			smtp_password_encrypted = EXCLUDED.smtp_password_encrypted,
			smtp_from_email = EXCLUDED.smtp_from_email,
			smtp_from_name = EXCLUDED.smtp_from_name,
			smtp_encryption = EXCLUDED.smtp_encryption,
			updated_at = CURRENT_TIMESTAMP
	`
	_, err := db.Exec(query,
		s.SMTPHost, s.SMTPPort, s.SMTPUsername, s.SMTPPasswordEnc,
		s.SMTPFromEmail, s.SMTPFromName, s.SMTPEncryption,
	)
	return err
}

func deleteInstanceSMTPSettings(db *sql.DB) error {
	_, err := db.Exec(`DELETE FROM instance_smtp_settings WHERE id = 1`)
	return err
}

func isInstanceSMTPConfigured(db *sql.DB) (bool, error) {
	var configured bool
	err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM instance_smtp_settings WHERE id = 1)`).Scan(&configured)
	return configured, err
}

func createPasswordResetToken(db *sql.DB, tokenHash, userID string, expiresAt time.Time) error {
	query := `
		INSERT INTO password_reset_tokens (token_hash, user_id, expires_at)
		VALUES ($1, $2, $3)
	`
	_, err := db.Exec(query, tokenHash, userID, expiresAt)
	return err
}

func claimPasswordResetToken(db *sql.DB, ctx context.Context, tokenHash, newPasswordHash string) (string, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var userID string
	err = tx.QueryRow(`
		UPDATE password_reset_tokens
		SET used = TRUE
		WHERE token_hash = $1 AND used = FALSE AND expires_at > NOW()
		RETURNING user_id
	`, tokenHash).Scan(&userID)
	if err != nil {
		return "", err
	}

	if _, err := tx.Exec(`UPDATE users SET password_hash = $1, must_change_password = FALSE, token_version = token_version + 1, updated_at = CURRENT_TIMESTAMP WHERE id = $2`, newPasswordHash, userID); err != nil {
		return "", err
	}

	if _, err := tx.Exec(`DELETE FROM refresh_tokens WHERE user_id = $1`, userID); err != nil {
		return "", err
	}

	if err := tx.Commit(); err != nil {
		return "", err
	}
	return userID, nil
}

func deleteExpiredPasswordResetTokens(db *sql.DB) error {
	query := `DELETE FROM password_reset_tokens WHERE expires_at < NOW() OR used = TRUE`
	_, err := db.Exec(query)
	return err
}

func createEmailChangeToken(db *sql.DB, currentTokenHash, newTokenHash, userID, newEmail string, expiresAt time.Time) error {
	if _, err := db.Exec(`DELETE FROM email_change_tokens WHERE user_id = $1`, userID); err != nil {
		return err
	}
	query := `
		INSERT INTO email_change_tokens (token_hash, new_token_hash, user_id, new_email, expires_at)
		VALUES ($1, $2, $3, $4, $5)
	`
	_, err := db.Exec(query, currentTokenHash, newTokenHash, userID, newEmail, expiresAt)
	return err
}

// claimEmailChangeToken records the confirmation of the address tokenHash was
// sent to and applies the change once both addresses have confirmed. Confirming
// the same link again while the change is pending has no further effect.
func claimEmailChangeToken(db *sql.DB, ctx context.Context, tokenHash string) (EmailChangeConfirmation, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return EmailChangeConfirmation{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// The row lock serializes simultaneous confirmations, so the later one sees
	// the earlier one and completes the change.
	var change EmailChangeConfirmation
	err = tx.QueryRow(`
		UPDATE email_change_tokens
		SET current_confirmed = current_confirmed OR token_hash = $1,
			new_confirmed = new_confirmed OR new_token_hash = $1
		WHERE (token_hash = $1 OR new_token_hash = $1)
			AND new_token_hash IS NOT NULL AND used = FALSE AND expires_at > NOW()
		RETURNING user_id, new_email, current_confirmed AND new_confirmed
	`, tokenHash).Scan(&change.UserID, &change.NewEmail, &change.Completed)
	if err != nil {
		return EmailChangeConfirmation{}, err
	}

	var taken string
	err = tx.QueryRow(`SELECT id FROM users WHERE email = $1 AND id <> $2 LIMIT 1`, change.NewEmail, change.UserID).Scan(&taken)
	if err == nil {
		return EmailChangeConfirmation{}, ErrEmailTaken
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return EmailChangeConfirmation{}, err
	}

	if change.Completed {
		if _, err := tx.Exec(`
			UPDATE email_change_tokens
			SET used = TRUE
			WHERE token_hash = $1 OR new_token_hash = $1
		`, tokenHash); err != nil {
			return EmailChangeConfirmation{}, err
		}

		if _, err := tx.Exec(`UPDATE users SET email = $1, token_version = token_version + 1 WHERE id = $2`, change.NewEmail, change.UserID); err != nil {
			return EmailChangeConfirmation{}, err
		}

		if _, err := tx.Exec(`DELETE FROM refresh_tokens WHERE user_id = $1`, change.UserID); err != nil {
			return EmailChangeConfirmation{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return EmailChangeConfirmation{}, err
	}
	return change, nil
}

func deleteExpiredEmailChangeTokens(db *sql.DB) error {
	query := `DELETE FROM email_change_tokens WHERE expires_at < NOW() OR used = TRUE`
	_, err := db.Exec(query)
	return err
}
