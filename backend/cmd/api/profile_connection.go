package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/megasecret"
	"backend/internal/oauth"
	"backend/internal/providerconn"
	"backend/internal/storage"
)

var (
	errProfileNotFound        = errors.New("profile not found")
	errProfileNotOwned        = errors.New("profile not owned")
	errProfileOwnership       = errors.New("profile ownership unavailable")
	errProfileSecret          = errors.New("profile secret unavailable")
	errProfileProvider        = errors.New("profile provider unavailable")
	errProfileConnectFailed   = errors.New("profile connection failed")
	errProfileInvalidProvider = errors.New("profile provider invalid")
)

type oauthRotationCache = oauth.RotationCache

func newOAuthRotationCache() *oauthRotationCache {
	return oauth.NewRotationCache()
}

// ownedProfileAccess centralizes ownership checks, secret decryption/encryption,
// OAuth token refresh, MEGA session persistence, and provider construction so
// feature handlers interact with owned profiles only at intent level.
type ownedProfileAccess struct {
	db              *sql.DB
	store           db.ProfileStore
	syncs           db.SyncStore
	encryptionKey   string
	providerFactory profileProviderFactory
	refreshOAuth    func(context.Context, string, string) (*oauth.TokenResponse, error)
	fetchAccount    func(context.Context, string, string) (oauth.Account, error)
	now             func() time.Time
	oauthRotations   *oauth.RotationCache
	oauthLocker      oauth.TokenLocker
	oauthCredentials *oauth.CredentialSource
}

// sharedRotationCache lazily creates the single OAuth rotation cache that
// profile access, sync, and the rotation daemon must share.
type sharedRotationCache struct {
	mu    sync.Mutex
	cache *oauth.RotationCache
}

func (c *sharedRotationCache) get() *oauth.RotationCache {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cache == nil {
		c.cache = oauth.NewRotationCache()
	}
	return c.cache
}

// newOwnedProfileAccess assembles profile access from explicit dependencies so
// it never needs the HTTP gateway.
func newOwnedProfileAccess(database *sql.DB, encryptionKey string, factory profileProviderFactory, locker oauth.TokenLocker, rotations *oauth.RotationCache) *ownedProfileAccess {
	return &ownedProfileAccess{
		db:              database,
		store:           storeFor(database, db.NewProfileStore),
		syncs:           storeFor(database, db.NewSyncStore),
		encryptionKey:   encryptionKey,
		providerFactory: factory,
		oauthRotations:  rotations,
		oauthLocker:     locker,
	}
}

// syncStore returns the injected sync store, falling back to one built on the
// database handle for callers that assemble the struct by hand.
func (a *ownedProfileAccess) syncStore() db.SyncStore {
	if a == nil {
		return nil
	}
	if a.syncs != nil {
		return a.syncs
	}
	return storeFor(a.db, db.NewSyncStore)
}

// profileStore returns the injected store, falling back to one built on the
// database handle for callers that assemble the struct by hand.
func (a *ownedProfileAccess) profileStore() db.ProfileStore {
	if a == nil {
		return nil
	}
	if a.store != nil {
		return a.store
	}
	return storeFor(a.db, db.NewProfileStore)
}

// profiles composes the shared profile access component from gateway state.
func (s *APIServer) profiles() *ownedProfileAccess {
	var locker oauth.TokenLocker
	if s.queue != nil {
		locker = s.queue
	}
	access := newOwnedProfileAccess(s.db, s.encryptionKey, s.providerFactory, locker, s.oauthRotations.get())
	access.oauthCredentials = s.oauthCredentials
	return access
}

func (a *ownedProfileAccess) currentTime() time.Time {
	if a != nil && a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *ownedProfileAccess) refreshToken(ctx context.Context, provider, refreshToken string) (*oauth.TokenResponse, error) {
	if a != nil && a.refreshOAuth != nil {
		return a.refreshOAuth(ctx, provider, refreshToken)
	}
	return a.oauthCredentials.RefreshToken(ctx, provider, refreshToken)
}

func (a *ownedProfileAccess) VerifyOwned(ctx context.Context, userID, profileID string) error {
	if userID == "" || profileID == "" {
		return errProfileNotFound
	}
	store := a.profileStore()
	if store == nil {
		return errProfileNotFound
	}
	owned, err := store.VerifyProfileOwnership(ctx, profileID, userID)
	if err != nil {
		return fmt.Errorf("%w: %w", errProfileOwnership, err)
	}
	if !owned {
		return errProfileNotOwned
	}
	return nil
}

func (a *ownedProfileAccess) LoadOwned(ctx context.Context, userID, profileID string) (*db.ConnectionProfile, error) {
	if err := a.VerifyOwned(ctx, userID, profileID); err != nil {
		return nil, err
	}
	profile, err := a.profileStore().GetConnectionProfile(ctx, profileID)
	if err != nil {
		return nil, errProfileNotFound
	}
	return profile, nil
}

func (a *ownedProfileAccess) EncryptProfileSecrets(provider, urlStr, password, refreshToken string) (string, string, error) {
	var passwordEnc string
	if password != "" {
		enc, err := crypto.EncryptWithDomain(password, a.encryptionKey, crypto.ConnectionCredentialDomain(oauth.UsesOAuth(provider, urlStr)))
		if err != nil {
			return "", "", fmt.Errorf("%w: %w", errProfileSecret, err)
		}
		passwordEnc = enc
	}
	var refreshEnc string
	if refreshToken != "" {
		enc, err := crypto.EncryptWithDomain(refreshToken, a.encryptionKey, crypto.DomainOAuthRefreshToken)
		if err != nil {
			return "", "", fmt.Errorf("%w: %w", errProfileSecret, err)
		}
		refreshEnc = enc
	}
	return passwordEnc, refreshEnc, nil
}

type ownedProfileSnapshot struct {
	Profile *db.ConnectionProfile
	Creds   persistedProfileCreds
}

func (a *ownedProfileAccess) SnapshotOwned(ctx context.Context, userID, profileID string) (ownedProfileSnapshot, error) {
	creds, profile, err := a.resolveCredentials(ctx, userID, profileID, profileCreds{}, refreshOAuthWhenExpiring, failOnProfileSecretError)
	if err != nil {
		return ownedProfileSnapshot{}, err
	}
	defer creds.clear()
	persisted, err := a.encryptCreds(creds)
	if err != nil {
		return ownedProfileSnapshot{}, fmt.Errorf("%w: %w", errProfileSecret, err)
	}
	return ownedProfileSnapshot{Profile: profile, Creds: persisted}, nil
}

type ownedProfileConnection struct {
	access   *ownedProfileAccess
	profile  *db.ConnectionProfile
	provider profileProvider
	ctx      context.Context
	creds    profileCreds
}

func (c *ownedProfileConnection) Profile() *db.ConnectionProfile { return c.profile }
func (c *ownedProfileConnection) Provider() profileProvider    { return c.provider }
func (c *ownedProfileConnection) Context() context.Context     { return c.ctx }

func (c *ownedProfileConnection) PersistSession(ctx context.Context) error {
	return c.access.persistMegaSession(ctx, c.profile, c.provider)
}

// TokenExpiresAt is when the OAuth access token of this connection expires.
func (c *ownedProfileConnection) TokenExpiresAt() sql.NullTime { return c.creds.TokenExpiresAt }

// EncryptedCredentials returns the credentials this connection works with, and
// for MEGA the session it has opened, encrypted for storage.
func (c *ownedProfileConnection) EncryptedCredentials() (persistedProfileCreds, error) {
	creds := c.creds
	creds.MegaSession = storage.MegaSession{}
	if megaProvider, ok := c.provider.(*storage.MegaProvider); ok {
		creds.MegaSession = megaProvider.Session()
	}
	return c.access.encryptCreds(creds)
}

// OAuthAccount asks the provider whose account this connection uses.
func (c *ownedProfileConnection) OAuthAccount(ctx context.Context) (oauth.Account, error) {
	return c.access.oauthAccount(ctx, c.creds.Provider, c.creds.Password)
}

func (a *ownedProfileAccess) oauthAccount(ctx context.Context, provider, token string) (oauth.Account, error) {
	if a.fetchAccount != nil {
		return a.fetchAccount(ctx, provider, token)
	}
	return a.oauthCredentials.GetAccount(ctx, provider, token)
}

// snapshotOAuthAccount asks the provider whose account a snapshot leads to.
func (a *ownedProfileAccess) snapshotOAuthAccount(ctx context.Context, snapshot requestConnectionSnapshot) (oauth.Account, error) {
	token, err := crypto.DecryptWithDomain(snapshot.Creds.PasswordEncrypted, a.encryptionKey, crypto.DomainOAuthAccessToken)
	if err != nil {
		return oauth.Account{}, fmt.Errorf("%w: %w", errProfileSecret, err)
	}
	defer crypto.ZeroString(&token)
	return a.oauthAccount(ctx, snapshot.Provider, token)
}

func (c *ownedProfileConnection) SyncJobOAuthTokens(syncJobID, role, expectedRefreshEncrypted string) error {
	if !oauth.UsesOAuth(c.creds.Provider, c.creds.URL) || c.creds.RefreshToken == "" {
		return nil
	}
	accessEncrypted, err := crypto.EncryptWithDomain(c.creds.Password, c.access.encryptionKey, crypto.DomainOAuthAccessToken)
	if err != nil {
		return fmt.Errorf("%w: %w", errProfileSecret, err)
	}
	refreshEncrypted, err := crypto.EncryptWithDomain(c.creds.RefreshToken, c.access.encryptionKey, crypto.DomainOAuthRefreshToken)
	if err != nil {
		return fmt.Errorf("%w: %w", errProfileSecret, err)
	}
	expiresAt := c.profile.TokenExpiresAt.Time
	if !c.profile.TokenExpiresAt.Valid {
		expiresAt = c.access.currentTime().Add(time.Hour)
	}
	rotated := db.EncryptedOAuthTokens{Access: accessEncrypted, Refresh: refreshEncrypted, ExpiresAt: expiresAt}
	if err := c.access.syncStore().SyncJobTokenSink(syncJobID, role).Persist(context.Background(), rotated, expectedRefreshEncrypted); err != nil && !errors.Is(err, db.ErrOAuthTokenConflict) {
		return err
	}
	return nil
}

func (c *ownedProfileConnection) Close() {
	if c.provider != nil {
		_ = c.provider.Close()
	}
	c.creds.clear()
}

func (a *ownedProfileAccess) openOwnedWithPolicy(ctx context.Context, userID, profileID string, refreshPolicy profileOAuthRefreshPolicy) (*ownedProfileConnection, error) {
	creds, profile, err := a.resolveCredentials(ctx, userID, profileID, profileCreds{}, refreshPolicy, failOnProfileSecretError)
	if err != nil {
		return nil, err
	}
	providerCtx := storage.WithLocalUserScope(ctx, userID)
	spec := creds.toSpec()
	if profile != nil && creds.Provider == "outlook" && profile.RefreshTokenEncrypted != "" {
		spec.Options = append(spec.Options, storage.WithOAuthTokenRefresher(a.profileTokenRefresher(userID, profile)))
	}
	provider, err := a.openProvider(providerCtx, spec)
	if err != nil {
		creds.clear()
		return nil, err
	}
	return &ownedProfileConnection{access: a, profile: profile, provider: provider, ctx: providerCtx, creds: creds}, nil
}

func (a *ownedProfileAccess) profileTokenRefresher(userID string, profile *db.ConnectionProfile) func(context.Context, bool) (string, error) {
	profileID := profile.ID
	providerName := profile.Provider
	return func(ctx context.Context, force bool) (string, error) {
		latest, err := a.profileStore().GetConnectionProfile(ctx, profileID)
		if err != nil {
			return "", err
		}
		if latest == nil || latest.UserID != userID {
			return "", errProfileNotOwned
		}
		fresh, err := a.refresher().EnsureFresh(ctx, oauth.TokenOwner{
			UserID:   userID,
			Provider: providerName,
			Label:    "connection profile " + profileID,
			Current:  profileToken(latest),
			Load: func(loadCtx context.Context) (oauth.StoredToken, error) {
				reloaded, err := a.profileStore().GetConnectionProfile(loadCtx, profileID)
				if err != nil {
					return oauth.StoredToken{}, err
				}
				if reloaded == nil || reloaded.UserID != userID {
					return oauth.StoredToken{}, errProfileNotOwned
				}
				return profileToken(reloaded), nil
			},
			Sink: func() db.OAuthTokenSink { return a.profileStore().TokenSink(profileID) },
		}, oauth.FreshOptions{Force: force})
		if err != nil {
			return "", err
		}
		if fresh.AccessToken != "" {
			return fresh.AccessToken, nil
		}
		return crypto.DecryptWithDomain(fresh.Stored.Access, a.encryptionKey, crypto.DomainOAuthAccessToken)
	}
}

func (a *ownedProfileAccess) OpenOwned(ctx context.Context, userID, profileID string) (*ownedProfileConnection, error) {
	return a.openOwnedWithPolicy(ctx, userID, profileID, refreshOAuthWhenExpiring)
}

// ResolveOwnedOAuthToken loads an owned profile, verifies its provider, refreshes
// its OAuth token if expiring, and returns the current access token.
func (a *ownedProfileAccess) ResolveOwnedOAuthToken(ctx context.Context, userID, profileID, expectedProvider string) (string, error) {
	creds, profile, err := a.resolveCredentials(ctx, userID, profileID, profileCreds{}, refreshOAuthWhenExpiring, failOnProfileSecretError)
	if err != nil {
		return "", err
	}
	defer creds.clear()
	if expectedProvider != "" && profile.Provider != expectedProvider {
		return "", errProfileInvalidProvider
	}
	return creds.Password, nil
}

func (a *ownedProfileAccess) TestOwned(ctx context.Context, userID, profileID string) (string, error) {
	connection, err := a.openOwnedWithPolicy(ctx, userID, profileID, refreshOAuthAlways)
	if err != nil {
		return "", err
	}
	defer connection.Close()

	connectCtx, cancel := context.WithTimeout(connection.ctx, 15*time.Second)
	defer cancel()
	ok, cerr := connection.provider.Connect(connectCtx)
	if !ok {
		if cerr != nil {
			return connection.profile.Provider, fmt.Errorf("%w: %w", errProfileConnectFailed, cerr)
		}
		return connection.profile.Provider, errProfileConnectFailed
	}
	if err := connection.PersistSession(ctx); err != nil {
		return connection.profile.Provider, fmt.Errorf("%w: %w", errProfileConnectFailed, err)
	}
	return connection.profile.Provider, nil
}

type requestConnectionInput struct {
	ProfileID       string
	DefaultProvider string
	NormalizeURL    bool
	Provider        string
	URL             string
	Username        string
	Password        string
	RefreshToken    string
	TokenExpiresAt  sql.NullTime
	TokenExpiresIn  int
}

type openedRequestConnection[T any] struct {
	Client   T
	Provider string
	URL      string
	Username string
	closeFn  func()
}

func (c *openedRequestConnection[T]) Close() {
	if c != nil && c.closeFn != nil {
		c.closeFn()
	}
}

type requestConnectionSnapshot struct {
	ProfileID       sql.NullString
	Provider        string
	URL             string
	Username        string
	HasPassword     bool
	HasRefreshToken bool
	TokenExpiresAt  sql.NullTime
	Creds           persistedProfileCreds
}

func (a *ownedProfileAccess) resolveRequestConnection(ctx context.Context, userID string, input requestConnectionInput) (profileCreds, error) {
	base := profileCreds{
		Provider:     input.Provider,
		URL:          input.URL,
		Username:     input.Username,
		Password:     input.Password,
		RefreshToken: input.RefreshToken,
	}
	var (
		creds profileCreds
		err   error
	)
	if input.ProfileID != "" {
		if userID == "" {
			return profileCreds{}, errProfileNotFound
		}
		creds, _, err = a.resolveCredentials(ctx, userID, input.ProfileID, base, refreshOAuthAlways, fallbackOnProfileSecretError)
		if err != nil {
			return profileCreds{}, err
		}
	} else {
		creds = base
	}
	if creds.Provider == "" && input.DefaultProvider != "" {
		creds.Provider = input.DefaultProvider
	}
	if input.NormalizeURL {
		creds.URL = normalizeProviderURL(creds.Provider, creds.URL)
	}
	return creds, nil
}

func wrapProfileProviderError(err error) error {
	if errors.Is(err, errProfileInvalidProvider) {
		return err
	}
	return fmt.Errorf("%w: %w", errProfileProvider, err)
}

func narrowProvider[T any](client profileProvider) (T, error) {
	typed, ok := any(client).(T)
	if !ok {
		if client != nil {
			_ = client.Close()
		}
		var zero T
		return zero, errProfileProvider
	}
	return typed, nil
}

func openRequestProviderFor[T any](access *ownedProfileAccess, ctx context.Context, userID string, input requestConnectionInput) (*openedRequestConnection[T], error) {
	creds, err := access.resolveRequestConnection(ctx, userID, input)
	if err != nil {
		return nil, err
	}
	providerCtx := ctx
	if userID != "" {
		providerCtx = storage.WithLocalUserScope(ctx, userID)
	}
	client, err := access.openProvider(providerCtx, creds.toSpec())
	if err != nil {
		creds.clear()
		return nil, err
	}
	typed, err := narrowProvider[T](client)
	if err != nil {
		creds.clear()
		return nil, err
	}
	return &openedRequestConnection[T]{
		Client:   typed,
		Provider: creds.Provider,
		URL:      creds.URL,
		Username: creds.Username,
		closeFn: func() {
			if client != nil {
				_ = client.Close()
			}
			creds.clear()
		},
	}, nil
}

func (a *ownedProfileAccess) SnapshotRequest(ctx context.Context, userID string, input requestConnectionInput) (requestConnectionSnapshot, error) {
	creds, err := a.resolveRequestConnection(ctx, userID, input)
	if err != nil {
		return requestConnectionSnapshot{}, err
	}
	defer creds.clear()

	tokenExpiresAt := creds.TokenExpiresAt
	if !tokenExpiresAt.Valid && creds.RefreshToken != "" {
		if input.TokenExpiresAt.Valid {
			tokenExpiresAt = input.TokenExpiresAt
		} else if input.TokenExpiresIn > 0 {
			tokenExpiresAt = sql.NullTime{Time: a.currentTime().Add(time.Duration(input.TokenExpiresIn) * time.Second), Valid: true}
		} else {
			tokenExpiresAt = sql.NullTime{Time: a.currentTime().Add(time.Hour), Valid: true}
		}
	}

	persisted, err := a.encryptCreds(creds)
	if err != nil {
		return requestConnectionSnapshot{}, fmt.Errorf("%w: %w", errProfileSecret, err)
	}
	return requestConnectionSnapshot{
		ProfileID:       sql.NullString{String: input.ProfileID, Valid: input.ProfileID != ""},
		Provider:        creds.Provider,
		URL:             creds.URL,
		Username:        creds.Username,
		HasPassword:     creds.Password != "",
		HasRefreshToken: creds.RefreshToken != "",
		TokenExpiresAt:  tokenExpiresAt,
		Creds:           persisted,
	}, nil
}

func (a *ownedProfileAccess) openDirectProvider(ctx context.Context, userID, provider, url, username, password string, megaSession storage.MegaSession) (profileProvider, error) {
	return a.openScopedProvider(ctx, userID, providerconn.Spec{
		Provider:          provider,
		URL:               url,
		Username:          username,
		PlaintextPassword: password,
		MegaSession:       megaSession,
	})
}

func (a *ownedProfileAccess) openScopedProvider(ctx context.Context, userID string, spec providerconn.Spec) (profileProvider, error) {
	providerCtx := ctx
	if userID != "" {
		providerCtx = storage.WithLocalUserScope(ctx, userID)
	}
	return a.openProvider(providerCtx, spec)
}

// profileCreds is task-scoped plaintext connection material. Callers that keep
// it past provider creation must call clear when the task finishes.
type profileCreds struct {
	Provider       string
	URL            string
	Username       string
	Password       string
	RefreshToken   string
	TokenExpiresAt sql.NullTime
	MegaSession    storage.MegaSession
}

func (c *profileCreds) clear() {
	crypto.ZeroString(&c.Password)
	crypto.ZeroString(&c.RefreshToken)
	clear(c.MegaSession.MasterKey)
}

func (c profileCreds) toSpec() providerconn.Spec {
	return providerconn.Spec{
		Provider:          c.Provider,
		URL:               c.URL,
		Username:          c.Username,
		PlaintextPassword: c.Password,
		MegaSession:       c.MegaSession,
	}
}

// profileProvider is the minimal provider lifecycle contract owned by
// connection-profile access.
type profileProvider interface {
	storage.ProviderLifecycle
	Connect(context.Context) (bool, error)
}

// persistedProfileCreds is the encrypted task snapshot of a resolved profile.
// It contains no plaintext and is safe to persist with a long-running job.
type persistedProfileCreds struct {
	PasswordEncrypted      string
	RefreshTokenEncrypted  sql.NullString
	MegaSessionIDEncrypted string
	MegaMasterKeyEncrypted string
}

func (a *ownedProfileAccess) encryptCreds(creds profileCreds) (persistedProfileCreds, error) {
	password, err := crypto.EncryptWithDomain(creds.Password, a.encryptionKey, crypto.ConnectionCredentialDomain(oauth.UsesOAuth(creds.Provider, creds.URL)))
	if err != nil {
		return persistedProfileCreds{}, err
	}
	persisted := persistedProfileCreds{PasswordEncrypted: password}
	if creds.RefreshToken != "" {
		refresh, err := crypto.EncryptWithDomain(creds.RefreshToken, a.encryptionKey, crypto.DomainOAuthRefreshToken)
		if err != nil {
			return persistedProfileCreds{}, err
		}
		persisted.RefreshTokenEncrypted = sql.NullString{String: refresh, Valid: true}
	}
	persisted.MegaSessionIDEncrypted, persisted.MegaMasterKeyEncrypted, err = a.encryptMegaSession(creds.MegaSession)
	if err != nil {
		return persistedProfileCreds{}, err
	}
	return persisted, nil
}

// refresher binds the profile access's shared rotation infrastructure.
func (a *ownedProfileAccess) refresher() *oauth.Refresher {
	return oauth.NewRefresher(oauth.RefresherConfig{
		Credentials:   a.oauthCredentials,
		DB:            a.db,
		Cache:         a.oauthRotations,
		Locker:        a.oauthLocker,
		EncryptionKey: a.encryptionKey,
		Now:           a.currentTime,
		Refresh:       a.refreshOAuth,
	})
}

func (a *ownedProfileAccess) openProvider(ctx context.Context, spec providerconn.Spec) (profileProvider, error) {
	if !storage.IsValidProvider(spec.Provider) {
		return nil, errProfileInvalidProvider
	}
	var (
		factory       providerconn.TypedProviderFactory[profileProvider]
		encryptionKey string
	)
	if a != nil {
		encryptionKey = a.encryptionKey
		if a.providerFactory != nil {
			factory = providerconn.TypedProviderFactory[profileProvider](a.providerFactory)
		}
	}
	client, err := providerconn.OpenWith[profileProvider](ctx, providerconn.New(encryptionKey, nil), spec, factory)
	if err != nil {
		if errors.Is(err, providerconn.ErrDecryptCredential) || errors.Is(err, providerconn.ErrDecodeMegaSession) {
			return nil, fmt.Errorf("%w: %w", errProfileSecret, err)
		}
		return nil, wrapProfileProviderError(err)
	}
	return client, nil
}

func (a *ownedProfileAccess) persistMegaSession(ctx context.Context, profile *db.ConnectionProfile, provider profileProvider) error {
	megaProvider, ok := provider.(*storage.MegaProvider)
	if !ok {
		return nil
	}
	sessionIDEncrypted, masterKeyEncrypted, err := a.encryptMegaSession(megaProvider.Session())
	if err != nil {
		return err
	}
	return a.profileStore().UpdateConnectionProfileMegaSession(ctx, profile.ID, sessionIDEncrypted, masterKeyEncrypted, profile.MegaSessionIDEncrypted)
}

func (a *ownedProfileAccess) encryptMegaSession(session storage.MegaSession) (string, string, error) {
	if session.ID == "" || len(session.MasterKey) == 0 {
		return "", "", nil
	}
	defer clear(session.MasterKey)
	sessionID, err := crypto.EncryptWithDomain(session.ID, a.encryptionKey, crypto.DomainMegaSessionID)
	if err != nil {
		return "", "", err
	}
	masterKey, err := crypto.EncryptWithDomain(base64.StdEncoding.EncodeToString(session.MasterKey), a.encryptionKey, crypto.DomainMegaMasterKey)
	if err != nil {
		return "", "", err
	}
	return sessionID, masterKey, nil
}

// profileOAuthRefreshPolicy chooses whether a saved OAuth access token is
// refreshed eagerly or only when it is missing or close to expiry.
type profileOAuthRefreshPolicy uint8

const (
	refreshOAuthAlways profileOAuthRefreshPolicy = iota
	refreshOAuthWhenExpiring
)

type profileSecretFailurePolicy uint8

const (
	failOnProfileSecretError profileSecretFailurePolicy = iota
	fallbackOnProfileSecretError
)

func (a *ownedProfileAccess) resolveCredentials(ctx context.Context, userID, profileID string, base profileCreds, refreshPolicy profileOAuthRefreshPolicy, secretFailurePolicy profileSecretFailurePolicy) (profileCreds, *db.ConnectionProfile, error) {
	if profileID == "" {
		return base, nil, nil
	}
	profile, err := a.LoadOwned(ctx, userID, profileID)
	if err != nil {
		return base, nil, err
	}
	creds := base
	creds.MegaSession.MasterKey = append([]byte(nil), base.MegaSession.MasterKey...)
	if profile.Provider != "" {
		creds.Provider = profile.Provider
	}
	if profile.URL != "" {
		creds.URL = profile.URL
	}
	if profile.Username != "" {
		creds.Username = profile.Username
	}
	if profile.PasswordEncrypted != "" && base.Password == "" {
		plain, decryptErr := crypto.DecryptBytesWithDomain(profile.PasswordEncrypted, a.encryptionKey, crypto.ConnectionCredentialDomain(oauth.UsesOAuth(creds.Provider, creds.URL)))
		if decryptErr != nil {
			if secretFailurePolicy == failOnProfileSecretError {
				creds.clear()
				return base, nil, fmt.Errorf("%w: %w", errProfileSecret, decryptErr)
			}
		} else {
			creds.Password = string(plain)
			clear(plain)
		}
	}
	if profile.RefreshTokenEncrypted != "" && base.RefreshToken == "" {
		plain, decryptErr := crypto.DecryptBytesWithDomain(profile.RefreshTokenEncrypted, a.encryptionKey, crypto.DomainOAuthRefreshToken)
		if decryptErr != nil {
			if secretFailurePolicy == failOnProfileSecretError {
				creds.clear()
				return base, nil, fmt.Errorf("%w: %w", errProfileSecret, decryptErr)
			}
		} else {
			creds.RefreshToken = string(plain)
			clear(plain)
		}
	}
	if creds.Provider == "mega" && (profile.MegaSessionIDEncrypted != "" || profile.MegaMasterKeyEncrypted != "") {
		session, decodeErr := megasecret.DecodeMegaSession(profile.MegaSessionIDEncrypted, profile.MegaMasterKeyEncrypted, a.encryptionKey)
		if decodeErr != nil {
			creds.clear()
			return base, nil, fmt.Errorf("%w: %w", errProfileSecret, decodeErr)
		}
		creds.MegaSession = session
	}
	if base.Password == "" && base.RefreshToken == "" {
		creds.TokenExpiresAt = profile.TokenExpiresAt
	}
	if creds.RefreshToken != "" && oauth.UsesOAuth(creds.Provider, creds.URL) {
		var err error
		creds, err = a.resolveAndRefreshOAuth(ctx, userID, base.Password == "", base.RefreshToken, profile, creds, refreshPolicy)
		if err != nil {
			creds.clear()
			return base, nil, err
		}
	}
	return creds, profile, nil
}

// resolveAndRefreshOAuth makes the OAuth tokens in creds usable. An access token
// from the request (allowRefresh false) is never refreshed; a refresh token from
// the request (suppliedRefresh) is refreshed in place of the stored one.
func (a *ownedProfileAccess) resolveAndRefreshOAuth(
	ctx context.Context,
	userID string,
	allowRefresh bool,
	suppliedRefresh string,
	profile *db.ConnectionProfile,
	creds profileCreds,
	refreshPolicy profileOAuthRefreshPolicy,
) (profileCreds, error) {
	if !allowRefresh {
		var backupStore oauth.RotationBackupStore
		if bs, ok := a.oauthLocker.(oauth.RotationBackupStore); ok {
			backupStore = bs
		}
		rotated, ok, err := oauth.LookupRotatedRefreshTokenWithStore(ctx, a.db, backupStore, a.oauthRotations, a.encryptionKey, userID, creds.Provider, creds.RefreshToken, a.currentTime())
		if err != nil {
			return creds, err
		}
		if ok {
			creds.RefreshToken = rotated
		}
		return creds, nil
	}

	fresh, err := a.refresher().EnsureFresh(ctx, oauth.TokenOwner{
		UserID:   userID,
		Provider: creds.Provider,
		Label:    "connection profile " + profile.ID,
		Current:  profileToken(profile),
		Load: func(loadCtx context.Context) (oauth.StoredToken, error) {
			latest, err := a.profileStore().GetConnectionProfile(loadCtx, profile.ID)
			if err != nil {
				return oauth.StoredToken{}, err
			}
			if latest == nil || latest.UserID != profile.UserID {
				return oauth.StoredToken{}, errProfileNotOwned
			}
			*profile = *latest
			return profileToken(profile), nil
		},
		Sink: func() db.OAuthTokenSink { return a.profileStore().TokenSink(profile.ID) },
	}, oauth.FreshOptions{
		Force:           refreshPolicy == refreshOAuthAlways,
		SuppliedRefresh: suppliedRefresh,
	})
	if err != nil {
		if errors.Is(err, oauth.ErrStoredTokenDecrypt) {
			err = fmt.Errorf("%w: %w", errProfileSecret, err)
		}
		return creds, err
	}
	profile.PasswordEncrypted = fresh.Stored.Access
	profile.RefreshTokenEncrypted = fresh.Stored.Refresh.String
	profile.TokenExpiresAt = fresh.Stored.ExpiresAt

	switch fresh.Outcome {
	case oauth.TokenUnchanged:
		return creds, nil
	case oauth.TokenAdopted:
		stored, err := crypto.DecryptWithDomain(profile.RefreshTokenEncrypted, a.encryptionKey, crypto.DomainOAuthRefreshToken)
		if err != nil {
			return creds, fmt.Errorf("%w: %w", errProfileSecret, err)
		}
		creds.RefreshToken = stored
	case oauth.TokenRotated:
		if fresh.RefreshToken != "" {
			creds.RefreshToken = fresh.RefreshToken
		}
	}
	creds.Password = fresh.AccessToken
	creds.TokenExpiresAt = fresh.ExpiresAt
	return creds, nil
}

func profileToken(profile *db.ConnectionProfile) oauth.StoredToken {
	return oauth.StoredToken{
		Access:    profile.PasswordEncrypted,
		Refresh:   sql.NullString{String: profile.RefreshTokenEncrypted, Valid: profile.RefreshTokenEncrypted != ""},
		ExpiresAt: profile.TokenExpiresAt,
	}
}

type profileProviderFactory func(context.Context, string, string, string, string, ...storage.ProviderOption) (profileProvider, error)
