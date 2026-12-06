package main

import (
	"database/sql"
	"net/http"

	"backend/internal/db"
	"backend/internal/oauth"
)

// accountDependencies contains only the infrastructure required by the
// account feature module: instance setup, registration, sessions, password and
// email changes, profile settings, OAuth login, and two-factor authentication.
// Cross-cutting request helpers are injected at module construction.
type accountDependencies struct {
	db                *sql.DB
	users             db.UserStore
	tokens            db.AuthTokenStore
	settings          db.SettingsStore
	oauthCredentials  *oauth.CredentialSource
	encryptionKey     string
	jwtSecret         string
	rateLimiter       rateLimiter
	dummyPasswordHash string
	getRedirectURI    func(*http.Request) string
	requestEnv
}

type accountAPI struct {
	accountDependencies
}

func newAccountAPI(deps accountDependencies) *accountAPI {
	deps.requestEnv = deps.requestEnv.withDefaults("account")
	if deps.users == nil {
		deps.users = userStoreFor(deps.db)
	}
	if deps.tokens == nil {
		deps.tokens = authTokenStoreFor(deps.db)
	}
	if deps.settings == nil {
		deps.settings = settingsStoreFor(deps.db)
	}
	if deps.getRedirectURI == nil {
		deps.getRedirectURI = defaultRedirectURI
	}
	return &accountAPI{accountDependencies: deps}
}

// authTokenStoreFor returns the PostgreSQL auth-token store, or nil when a module
// is built without a database handle (route-only tests).
func authTokenStoreFor(database *sql.DB) db.AuthTokenStore {
	if database == nil {
		return nil
	}
	return db.NewAuthTokenStore(database)
}

// settingsStoreFor returns the PostgreSQL settings store, or nil when a module is
// built without a database handle (route-only tests).
func settingsStoreFor(database *sql.DB) db.SettingsStore {
	if database == nil {
		return nil
	}
	return db.NewSettingsStore(database)
}

// auditStoreFor returns the PostgreSQL audit store, or nil when a module is
// built without a database handle (route-only tests).
func auditStoreFor(database *sql.DB) db.AuditStore {
	if database == nil {
		return nil
	}
	return db.NewAuditStore(database)
}

// backupAPIStoreFor returns the PostgreSQL backup API store, or nil when a module
// is built without a database handle (route-only tests).
func backupAPIStoreFor(database *sql.DB) db.BackupAPIStore {
	if database == nil {
		return nil
	}
	return db.NewBackupAPIStore(database)
}

// restoreAPIStoreFor returns the PostgreSQL restore API store, or nil when a
// module is built without a database handle (route-only tests).
func restoreAPIStoreFor(database *sql.DB) db.RestoreAPIStore {
	if database == nil {
		return nil
	}
	return db.NewRestoreAPIStore(database)
}

// restoreStoreFor returns the PostgreSQL restore orchestration store, or nil when
// built without a database handle (route-only tests).
func restoreStoreFor(database *sql.DB) db.RestoreStore {
	if database == nil {
		return nil
	}
	return db.NewRestoreStore(database)
}

// oauthProviderStoreFor returns the PostgreSQL OAuth provider store, or nil when
// a module is built without a database handle (route-only tests).
func oauthProviderStoreFor(database *sql.DB) db.OAuthProviderStore {
	if database == nil {
		return nil
	}
	return db.NewOAuthProviderStore(database)
}

// notificationStoreFor returns the PostgreSQL notification store, or nil when a
// module is built without a database handle (route-only tests).
func notificationStoreFor(database *sql.DB) db.NotificationStore {
	if database == nil {
		return nil
	}
	return db.NewNotificationStore(database)
}

// userStoreFor returns the PostgreSQL user store, or nil when a module is built
// without a database handle (route-only tests).
func userStoreFor(database *sql.DB) db.UserStore {
	if database == nil {
		return nil
	}
	return db.NewUserStore(database)
}

func (s *APIServer) accounts() *accountAPI {
	return newAccountAPI(accountDependencies{
		requestEnv:        s.requestEnv(),
		db:                s.db,
		users:             userStoreFor(s.db),
		tokens:            authTokenStoreFor(s.db),
		settings:          settingsStoreFor(s.db),
		oauthCredentials:  s.oauthCredentials,
		encryptionKey:     s.encryptionKey,
		jwtSecret:         s.jwtSecret,
		rateLimiter:       s.rateLimiter,
		dummyPasswordHash: s.dummyPasswordHash,
		getRedirectURI:    s.getRedirectURI,
	})
}

// routes returns the account feature's route definitions for gateway wiring.
// Public routes enforce their own protections (rate limits, trusted cookie
// origin, OAuth state, temporary 2FA tokens) inside the handlers.
func (api *accountAPI) routes() []routeSpec {
	return []routeSpec{
		// Instance setup, registration, and sessions.
		{pattern: "GET /api/auth/setup-status", access: routePublic, handler: api.handleGetSetupStatus},
		{pattern: "POST /api/auth/setup-admin", access: routePublic, handler: api.handleSetupAdmin},
		{pattern: "POST /api/auth/register", access: routePublic, handler: api.handleRegister},
		{pattern: "POST /api/auth/login", access: routePublic, handler: api.handleLogin},
		{pattern: "POST /api/auth/totp", access: routePublic, handler: api.handleTOTP},
		{pattern: "POST /api/auth/refresh", access: routePublic, handler: api.handleRefresh},
		{pattern: "POST /api/auth/logout", access: routePublic, handler: api.handleLogout},
		{pattern: "GET /api/auth/me", access: routeAuthenticated, handler: api.handleMe},
		{pattern: "GET /api/auth/sessions", access: routeAuthenticated, handler: api.handleListSessions},
		{pattern: "DELETE /api/auth/sessions/{id}", access: routeAuthenticated, handler: api.handleDeleteSession},

		// Profile settings.
		{pattern: "PUT /api/auth/me", access: routeAuthenticated, handler: api.handleUpdateProfile},
		{pattern: "PUT /api/auth/me/language", access: routeAuthenticated, handler: api.handleUpdateLanguage},
		{pattern: "POST /api/user/avatar", access: routeAuthenticated, handler: api.handleSetAvatar},
		{pattern: "DELETE /api/user/avatar", access: routeAuthenticated, handler: api.handleDeleteAvatar},

		// Password rotation must remain reachable with a must-change token.
		{pattern: "POST /api/auth/change-password", access: routeAllowMustChange, handler: api.handleChangePassword},

		// Two-factor authentication.
		{pattern: "GET /api/auth/2fa/setup", access: routeAuthenticated, handler: api.handle2FASetup},
		{pattern: "POST /api/auth/2fa/enable", access: routeAuthenticated, handler: api.handle2FAEnable},
		{pattern: "POST /api/auth/2fa/disable", access: routeAuthenticated, handler: api.handle2FADisable},
		{pattern: "GET /api/auth/2fa/status", access: routeAuthenticated, handler: api.handle2FAStatus},

		// Password reset and email change.
		{pattern: "GET /api/auth/password-reset-available", access: routePublic, handler: api.handleSMTPFeatureAvailable},
		{pattern: "POST /api/auth/forgot-password", access: routePublic, handler: api.handleForgotPassword},
		{pattern: "POST /api/auth/reset-password", access: routePublic, handler: api.handleResetPassword},
		{pattern: "GET /api/auth/email-change-available", access: routePublic, handler: api.handleSMTPFeatureAvailable},
		{pattern: "POST /api/auth/change-email", access: routeAuthenticated, handler: api.handleChangeEmail},
		{pattern: "POST /api/auth/confirm-email-change", access: routePublic, handler: api.handleConfirmEmailChange},

		// OAuth callbacks use their own state validation.
		{pattern: "GET /api/oauth/auth", access: routePublic, handler: api.handleOAuthAuth},
		{pattern: "GET /api/oauth/callback", access: routePublic, handler: api.handleOAuthCallback},
	}
}

// registerRoutes registers the account module's routes on mux. authenticated
// guards ordinary protected routes; allowMustChange guards password rotation,
// which must remain reachable while a forced password change is pending.
func (api *accountAPI) registerRoutes(mux *http.ServeMux, authenticated, allowMustChange func(http.Handler) http.Handler) {
	api.registerRoutesWithHandler(mux, authenticated, allowMustChange, nil)
}

func (api *accountAPI) registerRoutesWithHandler(mux *http.ServeMux, authenticated, allowMustChange func(http.Handler) http.Handler, overrideHandler http.HandlerFunc) {
	registerRouteSpecs(mux, api.routes(), authenticated, allowMustChange, nil, overrideHandler)
}
