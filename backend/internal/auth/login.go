package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/totp2fa"
)

const (
	LoginMaxAttempts  = 5
	LoginLockDuration = 15 * time.Minute
	TOTPMaxAttempts   = 5
	TOTPLockDuration  = 15 * time.Minute
)

// LoginOutcome describes what a login step decided.
type LoginOutcome string

const (
	LoginOutcomeSession            LoginOutcome = "session"
	LoginOutcomeTOTPRequired       LoginOutcome = "totp_required"
	LoginOutcomeMustChangePassword LoginOutcome = "must_change_password"
	LoginOutcomeRejected           LoginOutcome = "rejected"
)

// LoginRejection explains why a login step was rejected.
type LoginRejection string

const (
	RejectionNone                 LoginRejection = ""
	RejectionInvalidCredentials   LoginRejection = "invalid_credentials"
	RejectionAccountLocked        LoginRejection = "account_locked"
	RejectionUserDisabled         LoginRejection = "user_disabled"
	RejectionTOTPSessionInvalid   LoginRejection = "totp_session_invalid"
	RejectionTOTPNotEnabled       LoginRejection = "totp_not_enabled"
	RejectionTOTPLocked           LoginRejection = "totp_locked"
	RejectionTOTPInvalidCode      LoginRejection = "totp_invalid_code"
	RejectionTOTPSecretUnreadable LoginRejection = "totp_secret_unreadable"
)

// Session holds the credentials minted for a newly started login session.
type Session struct {
	User         *db.User
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
}

// LoginAuditEvent describes the audit entry a login step wants recorded.
type LoginAuditEvent struct {
	Action  db.AuditAction
	Target  string
	Actor   string
	Details map[string]interface{}
}

// LoginResult is the transport-independent decision produced by a login step.
// Handlers translate it into HTTP responses without repeating login rules.
type LoginResult struct {
	Outcome           LoginOutcome
	Rejection         LoginRejection
	Session           *Session
	TempSession       string
	UserID            string
	AccountJustLocked bool
	RetryAfter        time.Duration
	Audit             *LoginAuditEvent
}

// SecondFactorResult is the transport-independent outcome of verifying a TOTP
// code or backup code for a user.
type SecondFactorResult struct {
	Verified    bool
	Method      string
	Rejection   LoginRejection
	AuditReason string
	RetryAfter  time.Duration
}

// LoginConfig configures a LoginService.
type LoginConfig struct {
	Users             db.UserStore
	Tokens            db.AuthTokenStore
	JWTSecret         string
	EncryptionKey     string
	DummyPasswordHash string
	Logf              func(format string, args ...any)
	Now               func() time.Time
	CheckPassword     func(password, hash string) bool
}

// LoginService evaluates password login, second-factor login, and session
// creation in one place without depending on HTTP transport types.
type LoginService struct {
	users             db.UserStore
	tokens            db.AuthTokenStore
	jwtSecret         string
	encryptionKey     string
	dummyPasswordHash string
	logf              func(format string, args ...any)
	now               func() time.Time
	checkPassword     func(password, hash string) bool
}

// NewLoginService constructs a LoginService with safe defaults for optional hooks.
func NewLoginService(cfg LoginConfig) *LoginService {
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	checkPassword := cfg.CheckPassword
	if checkPassword == nil {
		checkPassword = CheckPasswordHash
	}
	return &LoginService{
		users:             cfg.Users,
		tokens:            cfg.Tokens,
		jwtSecret:         cfg.JWTSecret,
		encryptionKey:     cfg.EncryptionKey,
		dummyPasswordHash: cfg.DummyPasswordHash,
		logf:              logf,
		now:               now,
		checkPassword:     checkPassword,
	}
}

// LoginWithPassword verifies email + password credentials, enforces password
// lockout and timing parity, and decides the next login state.
func (s *LoginService) LoginWithPassword(ctx context.Context, email, password, userAgent string) (LoginResult, error) {
	u, err := s.users.GetUserByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			_ = s.checkPassword(password, s.dummyPasswordHash)
			return LoginResult{
				Outcome:   LoginOutcomeRejected,
				Rejection: RejectionInvalidCredentials,
				Audit: &LoginAuditEvent{
					Action:  db.AuditLoginFailed,
					Target:  email,
					Actor:   "",
					Details: map[string]interface{}{"reason": "no_such_user"},
				},
			}, nil
		}
		return LoginResult{}, err
	}

	passwordValid := s.checkPassword(password, u.PasswordHash)

	if u.LoginLockedUntil.Valid && s.now().Before(u.LoginLockedUntil.Time) {
		return LoginResult{
			Outcome:   LoginOutcomeRejected,
			Rejection: RejectionAccountLocked,
			UserID:    u.ID,
		}, nil
	}

	if !passwordValid {
		audit := &LoginAuditEvent{
			Action:  db.AuditLoginFailed,
			Target:  email,
			Actor:   u.ID,
			Details: map[string]interface{}{"reason": "bad_password"},
		}
		locked, lerr := s.users.IncrementLoginFailed(u.ID, LoginMaxAttempts, LoginLockDuration)
		if lerr != nil {
			s.logf("Login error: failed to record failed attempt for user %s: %v\n", u.ID, lerr)
		}
		if locked {
			return LoginResult{
				Outcome:           LoginOutcomeRejected,
				Rejection:         RejectionAccountLocked,
				UserID:            u.ID,
				AccountJustLocked: true,
				Audit:             audit,
			}, nil
		}
		return LoginResult{
			Outcome:   LoginOutcomeRejected,
			Rejection: RejectionInvalidCredentials,
			UserID:    u.ID,
			Audit:     audit,
		}, nil
	}

	// Only a caller who knows the password reaches the post-auth decision,
	// so a disabled account is never revealed to an unauthenticated caller.
	res, err := s.decidePostAuth(ctx, u, false, userAgent, func() {
		if rerr := s.users.ResetLoginFailed(u.ID); rerr != nil {
			s.logf("Login error: failed to reset failed attempts for user %s: %v\n", u.ID, rerr)
		}
	})
	switch res.Rejection {
	case RejectionUserDisabled:
		res.Audit = &LoginAuditEvent{
			Action:  db.AuditLoginFailed,
			Target:  email,
			Actor:   u.ID,
			Details: map[string]interface{}{"reason": "disabled"},
		}
	case RejectionInvalidCredentials:
		res.Audit = &LoginAuditEvent{
			Action:  db.AuditLoginFailed,
			Target:  email,
			Actor:   u.ID,
			Details: map[string]interface{}{"reason": "credentials_changed"},
		}
	default:
		res.Audit = &LoginAuditEvent{
			Action: db.AuditLoginSuccess,
			Target: email,
			Actor:  u.ID,
		}
	}
	return res, err
}

// LoginWithTOTP verifies a temporary 2FA session token and second-factor code,
// then runs the shared post-auth decision.
func (s *LoginService) LoginWithTOTP(ctx context.Context, tempSession, code, userAgent string) (LoginResult, error) {
	claims, err := Validate2FATempToken(tempSession, s.jwtSecret)
	if err != nil {
		return LoginResult{
			Outcome:   LoginOutcomeRejected,
			Rejection: RejectionTOTPSessionInvalid,
		}, nil
	}

	u, err := s.users.GetUserByIDContext(ctx, claims.UserID)
	if errors.Is(err, sql.ErrNoRows) {
		return LoginResult{
			Outcome:   LoginOutcomeRejected,
			Rejection: RejectionTOTPSessionInvalid,
		}, nil
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("failed to load user %s: %w", claims.UserID, err)
	}

	// The account may have been suspended or its credentials changed while the
	// second factor was pending.
	if !u.Active {
		return LoginResult{
			Outcome:   LoginOutcomeRejected,
			Rejection: RejectionUserDisabled,
			UserID:    u.ID,
		}, nil
	}
	if claims.TokenVersion != u.TokenVersion {
		return LoginResult{
			Outcome:   LoginOutcomeRejected,
			Rejection: RejectionTOTPSessionInvalid,
			UserID:    u.ID,
		}, nil
	}
	if !u.TotpEnabled {
		return LoginResult{
			Outcome:   LoginOutcomeRejected,
			Rejection: RejectionTOTPNotEnabled,
			UserID:    u.ID,
		}, nil
	}

	sf, err := s.VerifySecondFactor(ctx, u, code)
	if !sf.Verified {
		res := LoginResult{
			Outcome:    LoginOutcomeRejected,
			Rejection:  sf.Rejection,
			RetryAfter: sf.RetryAfter,
			UserID:     u.ID,
		}
		if sf.AuditReason != "" {
			res.Audit = &LoginAuditEvent{
				Action:  db.Audit2FAFailed,
				Target:  u.ID,
				Actor:   u.ID,
				Details: map[string]interface{}{"operation": "login", "reason": sf.AuditReason},
			}
		}
		return res, err
	}

	res, err := s.decidePostAuth(ctx, u, true, userAgent, nil)
	res.Audit = &LoginAuditEvent{
		Action:  db.Audit2FAVerified,
		Target:  u.ID,
		Actor:   u.ID,
		Details: map[string]interface{}{"method": sf.Method},
	}
	return res, err
}

// decidePostAuth decides the login result after credentials for u have been
// verified. Both password login and second-factor login use it so account
// status, forced password rotation, second-factor gating, and session creation
// live in one place.
func (s *LoginService) decidePostAuth(
	ctx context.Context,
	u *db.User,
	secondFactorVerified bool,
	userAgent string,
	onActive func(),
) (LoginResult, error) {
	if !u.Active {
		return LoginResult{
			Outcome:   LoginOutcomeRejected,
			Rejection: RejectionUserDisabled,
			UserID:    u.ID,
		}, nil
	}

	if onActive != nil {
		onActive()
	}

	if u.MustChangePassword {
		mustToken, err := GenerateMustChangePasswordToken(u, s.jwtSecret)
		if err != nil {
			return LoginResult{UserID: u.ID}, fmt.Errorf("failed to generate must-change token for user %s: %w", u.ID, err)
		}
		return LoginResult{
			Outcome:     LoginOutcomeMustChangePassword,
			TempSession: mustToken,
			UserID:      u.ID,
		}, nil
	}

	if !secondFactorVerified && u.TotpEnabled {
		tempToken, err := Generate2FATempToken(u, s.jwtSecret)
		if err != nil {
			return LoginResult{UserID: u.ID}, fmt.Errorf("failed to generate 2FA temp token for user %s: %w", u.ID, err)
		}
		return LoginResult{
			Outcome:     LoginOutcomeTOTPRequired,
			TempSession: tempToken,
			UserID:      u.ID,
		}, nil
	}

	session, err := s.StartSession(ctx, u, userAgent)
	switch {
	case errors.Is(err, db.ErrSessionUserDisabled):
		return LoginResult{
			Outcome:   LoginOutcomeRejected,
			Rejection: RejectionUserDisabled,
			UserID:    u.ID,
		}, nil
	case errors.Is(err, db.ErrSessionCredentialsChanged):
		rejection := RejectionInvalidCredentials
		if secondFactorVerified {
			rejection = RejectionTOTPSessionInvalid
		}
		return LoginResult{
			Outcome:   LoginOutcomeRejected,
			Rejection: rejection,
			UserID:    u.ID,
		}, nil
	case err != nil:
		return LoginResult{UserID: u.ID}, err
	}
	return LoginResult{
		Outcome: LoginOutcomeSession,
		Session: session,
		UserID:  u.ID,
	}, nil
}

// StartSession mints a fresh access and refresh token pair, stores the hashed
// refresh token with SessionLifetime, and updates last_login_at. u must be the
// row the caller's credentials were checked against: if the account changed
// since, it returns db.ErrSessionCredentialsChanged or db.ErrSessionUserDisabled.
func (s *LoginService) StartSession(ctx context.Context, u *db.User, userAgent string) (*Session, error) {
	accessToken, err := GenerateAccessToken(u, s.jwtSecret)
	if err != nil {
		return nil, fmt.Errorf("failed to generate access token for user %s: %w", u.ID, err)
	}

	refreshToken, err := GenerateRefreshToken()
	if err != nil {
		return nil, fmt.Errorf("failed to generate refresh token for user %s: %w", u.ID, err)
	}

	expiresAt := s.now().Add(SessionLifetime)
	if err := s.tokens.StoreRefreshToken(ctx, HashToken(refreshToken), u.ID, u.TokenVersion, expiresAt, userAgent); err != nil {
		return nil, fmt.Errorf("failed to store refresh token for user %s: %w", u.ID, err)
	}

	if ts, err := s.users.UpdateLastLoginAt(u.ID); err != nil {
		s.logf("issueTokens: failed to update last_login_at for user %s: %v\n", u.ID, err)
	} else {
		u.LastLoginAt = &ts
	}

	return &Session{
		User:         u,
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresAt:    expiresAt,
	}, nil
}

// VerifySecondFactor checks a TOTP code or single-use backup code for u and
// enforces the shared failed-attempt lockout. The lockout is checked before the
// code so a locked account leaks no attempt state via timing or responses.
//
// If the TOTP secret cannot be decrypted (e.g. ENCRYPTION_SECRET_KEY was
// replaced), only backup codes are accepted; any other code still counts toward
// the lockout and returns RejectionTOTPSecretUnreadable.
func (s *LoginService) VerifySecondFactor(ctx context.Context, u *db.User, code string) (SecondFactorResult, error) {
	now := s.now()
	if u.TotpLockedUntil.Valid && now.Before(u.TotpLockedUntil.Time) {
		retryAfter := u.TotpLockedUntil.Time.Sub(now)
		if retryAfter < time.Second {
			retryAfter = time.Second
		}
		return SecondFactorResult{
			Rejection:   RejectionTOTPLocked,
			AuditReason: "locked",
			RetryAfter:  retryAfter,
		}, nil
	}

	rejection, rejectionReason := RejectionTOTPInvalidCode, "invalid_code"
	var step int64
	valid := false
	secret, err := s.TOTPSecret(u)
	if err != nil {
		s.logf("TOTP secret of user %s is unreadable, accepting backup codes only: %v\n", u.ID, err)
		rejection, rejectionReason = RejectionTOTPSecretUnreadable, "secret_unreadable"
	} else {
		step, valid = totp2fa.MatchStep(secret, code, now)
	}

	// Consuming the step rejects a replayed code and clears the failure counter.
	method := "totp"
	if valid {
		valid, err = s.users.ConsumeTOTPStep(ctx, u.ID, step)
		if err != nil {
			return SecondFactorResult{}, fmt.Errorf("failed to consume TOTP step for user %s: %w", u.ID, err)
		}
	} else {
		usedBackupCode, err := consumeTOTPBackupCode(ctx, s.users, u, code)
		if err != nil {
			return SecondFactorResult{}, fmt.Errorf("failed to consume backup code for user %s: %w", u.ID, err)
		}
		// A false result is either an invalid backup code or one another request
		// already consumed; intentionally account for both as authentication failures.
		valid = usedBackupCode
		method = "backup_code"
	}

	if !valid {
		locked, lerr := s.users.IncrementTOTPFailed(u.ID, TOTPMaxAttempts, TOTPLockDuration)
		if lerr != nil {
			return SecondFactorResult{AuditReason: rejectionReason}, fmt.Errorf("failed to increment attempts for user %s: %w", u.ID, lerr)
		}
		if locked {
			return SecondFactorResult{
				Rejection:   RejectionTOTPLocked,
				AuditReason: rejectionReason,
				RetryAfter:  TOTPLockDuration,
			}, nil
		}
		return SecondFactorResult{
			Rejection:   rejection,
			AuditReason: rejectionReason,
		}, nil
	}

	return SecondFactorResult{
		Verified: true,
		Method:   method,
	}, nil
}

// TOTPSecret returns the decrypted TOTP secret of u. A missing secret is an
// error, because codes for an empty secret can be computed by anyone.
func (s *LoginService) TOTPSecret(u *db.User) (string, error) {
	secret, err := crypto.DecryptWithDomain(u.TotpSecretEnc, s.encryptionKey, crypto.DomainTOTPSecret)
	if err != nil {
		return "", err
	}
	if secret == "" {
		return "", errors.New("no TOTP secret stored")
	}
	return secret, nil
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
