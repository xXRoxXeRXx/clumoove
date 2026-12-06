package oauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
)

// defaultAccessTokenLifetime applies when a provider omits expires_in.
const defaultAccessTokenLifetime = time.Hour

// Failure stages of refreshing and persisting a rotated pair. Refresh wraps
// them so callers can distinguish provider, encryption, and storage failures
// without parsing messages.
var (
	ErrProviderRefresh     = errors.New("refresh OAuth token with provider")
	ErrRotatedTokenEncrypt = errors.New("encrypt rotated OAuth tokens")
	ErrRotatedTokenPersist = errors.New("persist rotated OAuth tokens")
)

// RefresherConfig is the infrastructure every OAuth refresh shares. It is wired
// once per component, so call sites describe only what differs per owner.
type RefresherConfig struct {
	// Credentials supplies provider client IDs, secrets, and HTTP refresh calls.
	Credentials *CredentialSource
	DB          *sql.DB
	Rotations   db.OAuthRotationStore
	BackupStore RotationBackupStore
	Cache       *RotationCache
	LocalLocks  *KeyLockSet
	Locker      TokenLocker
	// Migrations and Syncs are optional stores required only when calling the
	// migration or sync job lifecycle helpers (EnsureFresh* / ForceRefresh*).
	Migrations JobMigrationStore
	Syncs      JobSyncStore
	// EncryptionKey is ENCRYPTION_SECRET_KEY. It encrypts rotated tokens before
	// they reach a sink and nothing else; token signing keys never come here.
	EncryptionKey string
	// Now is the clock for rotation history and token expiry; defaults to time.Now.
	Now func() time.Time
	// Refresh optionally overrides Credentials.RefreshToken (primarily for tests).
	Refresh func(ctx context.Context, provider, refreshToken string) (*TokenResponse, error)
}

// Refresher runs token-locked, chain-aware OAuth refreshes against shared
// infrastructure and coordinates migration/sync job token lifecycles.
// See RefreshWithRotationLock for the locking guarantees.
type Refresher struct {
	cfg      RefresherConfig
	jobLocks KeyLockSet
}

// NewRefresher returns a Refresher bound to cfg. A Locker holding a nil pointer
// (for example an unconfigured *queue.Queue) is treated as no locker, so callers
// can pass an optional dependency straight through.
func NewRefresher(cfg RefresherConfig) *Refresher {
	if v := reflect.ValueOf(cfg.Locker); v.Kind() == reflect.Pointer && v.IsNil() {
		cfg.Locker = nil
	}
	if cfg.Rotations == nil && cfg.DB != nil {
		cfg.Rotations = db.NewOAuthRotationStore(cfg.DB)
	}
	return &Refresher{cfg: cfg}
}

// LockedState is returned by OwnerRefresh.OnLocked to direct the refresh after
// re-reading the owner's row under the rotation lock.
type LockedState struct {
	// Adopt, when true, ends the refresh early using AdoptedAccess without
	// calling the provider.
	Adopt         bool
	AdoptedAccess string
	// UpdatedRefreshToken, when non-empty and different from the locked token,
	// releases the current lock and re-acquires the lock on the newer token.
	UpdatedRefreshToken string
	// ExpectedRefresh, when non-empty, replaces OwnerRefresh.ExpectedRefresh
	// for the compare-and-swap check when persisting to Sink.
	ExpectedRefresh string
	// SkipPersist, when true, leaves Sink untouched while still recording
	// rotation history.
	SkipPersist bool
	// ExtraAliases lists additional pre-rotation refresh tokens to record as
	// rotation aliases alongside the locked and initial tokens.
	ExtraAliases []string
}

// OwnerRefresh describes one refresh: whose token it is, its compare-and-swap
// anchor, where the rotated pair goes, and optional lifecycle hooks.
type OwnerRefresh struct {
	UserID   string
	Provider string
	// RefreshToken is the owner's current plaintext refresh token.
	RefreshToken string
	// Label names the owner in persistence errors, for example "migration source".
	Label string
	// Sink receives the rotated pair, encrypted, once the provider issued it.
	// A nil Sink only records rotation history.
	Sink db.OAuthTokenSink
	// ExpectedRefresh is the encrypted refresh token the owner's row must still
	// hold when persisting to Sink. OnLocked may advance it via LockedState.
	ExpectedRefresh string
	// ExtraAliases lists additional pre-rotation refresh tokens to record as
	// aliases. OnLocked may append more via LockedState.ExtraAliases.
	ExtraAliases []string

	// OnWait is invoked when distributed lock acquisition contends. Returning
	// adopted=true lets the caller adopt another worker's already-committed token.
	OnWait func(ctx context.Context) (adoptedAccess string, adopted bool)
	// OnLocked is invoked inside the token lock after re-checking rotation
	// history.
	OnLocked func(ctx context.Context, currentToken string) (LockedState, error)
	// AdoptSuperseded is called when the sink reports the row was rotated by
	// someone else. Returning ok adopts that winner's access token (encrypted or
	// plaintext, whichever the caller works in); otherwise the refresh fails with
	// db.ErrOAuthTokenConflict.
	AdoptSuperseded func(ctx context.Context) (adoptedAccess string, ok bool)
}

// Refresh refreshes the owner's token under the rotation lock and persists the
// result through its sink.
func (r *Refresher) Refresh(ctx context.Context, req OwnerRefresh) (RotationRefreshResult, error) {
	expectedRefresh := req.ExpectedRefresh
	skipPersist := false
	extraAliases := append([]string(nil), req.ExtraAliases...)
	var persisted *db.EncryptedOAuthTokens

	rotation := RotationRefreshRequest{
		DB:            r.cfg.DB,
		Rotations:     r.cfg.Rotations,
		BackupStore:   r.cfg.BackupStore,
		Cache:         r.cfg.Cache,
		LocalLocks:    r.cfg.LocalLocks,
		Locker:        r.cfg.Locker,
		EncryptionKey: r.cfg.EncryptionKey,
		UserID:        req.UserID,
		Provider:      req.Provider,
		RefreshToken:  req.RefreshToken,
		Now:           r.now,
		Refresh:       r.refreshWithProvider,
		ExtraAliases: func() []string {
			return extraAliases
		},
		OnWait: req.OnWait,
	}
	if req.OnLocked != nil {
		rotation.OnLocked = func(lockCtx context.Context, currentToken string) (string, bool, string, error) {
			state, err := req.OnLocked(lockCtx, currentToken)
			if err != nil {
				return "", false, "", err
			}
			if state.ExpectedRefresh != "" {
				expectedRefresh = state.ExpectedRefresh
			}
			skipPersist = state.SkipPersist
			extraAliases = append([]string(nil), req.ExtraAliases...)
			if len(state.ExtraAliases) > 0 {
				extraAliases = append(extraAliases, state.ExtraAliases...)
			}
			return state.AdoptedAccess, state.Adopt, state.UpdatedRefreshToken, nil
		}
	}
	if req.Sink != nil {
		rotation.Persist = func(persistCtx context.Context, _ string, resp *TokenResponse) (string, bool, error) {
			adoptedAccess, adopted, stored, err := r.persistRotation(persistCtx, req, expectedRefresh, skipPersist, resp)
			if err != nil {
				return "", false, err
			}
			if stored != nil {
				persisted = stored
			}
			return adoptedAccess, adopted, nil
		}
	}
	res, err := RefreshWithRotationLock(ctx, rotation)
	if err != nil {
		return RotationRefreshResult{}, err
	}
	if !res.Adopted && persisted != nil {
		res.Persisted = persisted
	}
	return res, nil
}

func (r *Refresher) refreshWithProvider(ctx context.Context, provider, refreshToken string) (*TokenResponse, error) {
	var (
		resp *TokenResponse
		err  error
	)
	if r.cfg.Refresh != nil {
		resp, err = r.cfg.Refresh(ctx, provider, refreshToken)
	} else {
		resp, err = r.cfg.Credentials.RefreshToken(ctx, provider, refreshToken)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrProviderRefresh, err)
	}
	return resp, nil
}

func (r *Refresher) now() time.Time {
	if r.cfg.Now != nil {
		return r.cfg.Now()
	}
	return time.Now()
}

func (r *Refresher) persistRotation(
	ctx context.Context,
	req OwnerRefresh,
	expectedRefresh string,
	skipPersist bool,
	resp *TokenResponse,
) (string, bool, *db.EncryptedOAuthTokens, error) {
	if skipPersist {
		return "", false, nil, nil
	}
	access, err := crypto.EncryptWithDomain(resp.AccessToken, r.cfg.EncryptionKey, crypto.DomainOAuthAccessToken)
	if err != nil {
		return "", false, nil, fmt.Errorf("%w: %s access token: %w", ErrRotatedTokenEncrypt, req.Label, err)
	}
	refresh, err := crypto.EncryptWithDomain(resp.RefreshToken, r.cfg.EncryptionKey, crypto.DomainOAuthRefreshToken)
	if err != nil {
		return "", false, nil, fmt.Errorf("%w: %s refresh token: %w", ErrRotatedTokenEncrypt, req.Label, err)
	}
	lifetime := time.Duration(resp.ExpiresIn) * time.Second
	if resp.ExpiresIn <= 0 {
		lifetime = defaultAccessTokenLifetime
	}
	tokens := db.EncryptedOAuthTokens{Access: access, Refresh: refresh, ExpiresAt: r.now().Add(lifetime)}

	if err := req.Sink.Persist(ctx, tokens, expectedRefresh); err != nil {
		if errors.Is(err, db.ErrOAuthTokenConflict) && req.AdoptSuperseded != nil {
			if winner, ok := req.AdoptSuperseded(ctx); ok {
				return winner, true, nil, nil
			}
		}
		return "", false, nil, fmt.Errorf("%w: %s: %w", ErrRotatedTokenPersist, req.Label, err)
	}
	return "", false, &tokens, nil
}

// AdoptDecryptedWinner builds an AdoptSuperseded hook for owners whose callers
// work with plaintext access tokens: it loads the encrypted access token the
// winning rotation stored and decrypts it. Any load or decrypt failure declines
// adoption, which surfaces the superseded error instead.
func (r *Refresher) AdoptDecryptedWinner(load func(ctx context.Context) (accessEncrypted string, err error)) func(ctx context.Context) (string, bool) {
	return func(ctx context.Context) (string, bool) {
		accessEncrypted, err := load(ctx)
		if err != nil {
			return "", false
		}
		access, err := crypto.DecryptWithDomain(accessEncrypted, r.cfg.EncryptionKey, crypto.DomainOAuthAccessToken)
		return access, err == nil
	}
}
