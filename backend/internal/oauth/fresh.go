package oauth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
)

// defaultFreshMargin is how long before its expiry an access token already
// counts as expired, so it cannot run out between the check and its use.
const defaultFreshMargin = 2 * time.Minute

var (
	// ErrNoRefreshToken means a refresh is due but the owner stores no refresh token.
	ErrNoRefreshToken = errors.New("no OAuth refresh token is stored")
	// ErrOwnerReload means the owner's stored credentials could not be re-read
	// under the token lock, so nothing was refreshed.
	ErrOwnerReload = errors.New("reload stored OAuth credentials")
	// ErrStoredTokenDecrypt means a stored token could not be decrypted.
	ErrStoredTokenDecrypt = errors.New("decrypt stored OAuth token")
)

// StoredToken is the OAuth credential an owner stores. Both secrets are encrypted.
type StoredToken struct {
	Access    string
	Refresh   sql.NullString
	ExpiresAt sql.NullTime
}

// TokenOwner is the adapter through which EnsureFresh reaches one stored
// credential, for example the source side of a migration.
type TokenOwner struct {
	UserID   string
	Provider string
	// Label names this credential uniquely, for example "migration <id> source".
	Label string
	// Current is the credential as the caller last read it.
	Current StoredToken
	// Load re-reads the stored credential. An error stops the refresh.
	Load func(ctx context.Context) (StoredToken, error)
	// Sink returns where a rotated pair is persisted. It is only called when a
	// refresh is due.
	Sink func() db.OAuthTokenSink
}

// FreshOptions holds the deliberate differences between callers.
type FreshOptions struct {
	// Margin is the remaining lifetime below which a token is refreshed;
	// 2 minutes when zero.
	Margin time.Duration
	// Force refreshes a token that has not expired, for example because the
	// provider rejected it. A token someone else stored in the meantime is
	// still adopted.
	Force bool
	// SuppliedRefresh is a plaintext refresh token taken from a request. It is
	// always refreshed, in place of the stored one. The result is persisted only
	// if the supplied token is, or was rotated into, the stored one; a foreign
	// token never changes the owner.
	SuppliedRefresh string
}

// FreshOutcome tells how EnsureFresh arrived at its result.
type FreshOutcome uint8

const (
	// TokenUnchanged means the current token needed no refresh.
	TokenUnchanged FreshOutcome = iota
	// TokenAdopted means a concurrent refresh had already stored a newer token.
	TokenAdopted
	// TokenRotated means the provider issued a new token.
	TokenRotated
)

// FreshToken is the result of EnsureFresh.
type FreshToken struct {
	Outcome FreshOutcome
	// Stored is what the owner stores now, encrypted.
	Stored StoredToken
	// AccessToken is the plaintext access token, unless Outcome is TokenUnchanged.
	AccessToken string
	// RefreshToken is the plaintext refresh token if Outcome is TokenRotated.
	RefreshToken string
	// ExpiresAt is when the access token expires. It differs from
	// Stored.ExpiresAt only after refreshing a foreign supplied token.
	ExpiresAt sql.NullTime
}

// EnsureFresh returns a usable access token for owner, refreshing it under the
// rotation lock if it is due. These rules apply to every owner:
//
//   - A token without a stored expiry is refreshed. Its age is unknown, and the
//     refresh records an expiry, so this happens at most once.
//   - If the credentials cannot be re-read under the lock, the refresh stops with
//     ErrOwnerReload. The provider may invalidate the old refresh token, which
//     must not be risked on outdated state or a database that cannot store the
//     replacement.
//   - If the credentials changed while waiting or persisting, the stored winner
//     is adopted. If its access token is due too, its refresh token is used while
//     waiting; after a conflict on persisting, db.ErrOAuthTokenConflict is returned.
//   - If a refresh is due without a refresh token, it fails with ErrNoRefreshToken.
//   - Providers without OAuth are returned unchanged.
func (r *Refresher) EnsureFresh(ctx context.Context, owner TokenOwner, opts FreshOptions) (FreshToken, error) {
	current := owner.Current
	unchanged := FreshToken{Stored: current, ExpiresAt: current.ExpiresAt}
	if !IsProvider(owner.Provider) {
		return unchanged, nil
	}
	if opts.Margin <= 0 {
		opts.Margin = defaultFreshMargin
	}
	supplied := opts.SuppliedRefresh != ""
	if !supplied && !opts.Force && r.isFresh(current, opts.Margin) {
		return unchanged, nil
	}

	refresh := opts.SuppliedRefresh
	if !supplied {
		var err error
		if refresh, err = r.decryptRefresh(owner, current); err != nil {
			return FreshToken{}, err
		}
	}
	defer crypto.ZeroString(&refresh)

	latest := current
	reload := func(ctx context.Context) error {
		stored, err := owner.Load(ctx)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrOwnerReload, owner.Label, err)
		}
		latest = stored
		return nil
	}
	adoptable := func() bool {
		if supplied || (opts.Force && latest.Access == current.Access) {
			return false
		}
		return r.isFresh(latest, opts.Margin)
	}
	expectedRefresh := current.Refresh.String

	// Hold the owner's lock alongside the token lock so concurrent refreshes of
	// one owner serialize even if the underlying token rotates.
	defer r.ownerLocks.Lock(owner.Label)()

	res, err := r.Refresh(ctx, OwnerRefresh{
		UserID:          owner.UserID,
		Provider:        owner.Provider,
		RefreshToken:    refresh,
		Label:           owner.Label,
		Sink:            owner.Sink(),
		ExpectedRefresh: expectedRefresh,
		OnWait: func(waitCtx context.Context) (string, bool) {
			if reload(waitCtx) != nil || !adoptable() {
				return "", false
			}
			access, err := r.decryptAccess(owner, latest)
			return access, err == nil
		},
		OnLocked: func(lockCtx context.Context, target string) (LockedState, error) {
			if err := reload(lockCtx); err != nil {
				return LockedState{}, err
			}
			if adoptable() {
				access, err := r.decryptAccess(owner, latest)
				return LockedState{Adopt: true, AdoptedAccess: access}, err
			}
			if supplied {
				// An unreadable stored token cannot be the supplied one.
				stored, _ := r.decryptRefresh(owner, latest)
				if stored == "" || (!sameSecret(opts.SuppliedRefresh, stored) && !sameSecret(target, stored)) {
					return LockedState{SkipPersist: true}, nil
				}
				return LockedState{ExpectedRefresh: latest.Refresh.String, ExtraAliases: []string{stored}}, nil
			}
			if latest.Refresh.String == expectedRefresh {
				return LockedState{}, nil
			}
			stored, err := r.decryptRefresh(owner, latest)
			if err != nil {
				return LockedState{}, err
			}
			expectedRefresh = latest.Refresh.String
			return LockedState{UpdatedRefreshToken: stored, ExpectedRefresh: expectedRefresh}, nil
		},
		AdoptSuperseded: func(persistCtx context.Context) (string, bool) {
			slog.InfoContext(persistCtx, "oauth_token_update_conflict", slog.String("owner", owner.Label))
			// A sink also reports a conflict when the owner no longer accepts
			// tokens. Its credential is then unchanged and as outdated as before.
			outdated := latest.Access
			if reload(persistCtx) != nil || latest.Access == outdated || !r.isFresh(latest, opts.Margin) {
				return "", false
			}
			access, err := r.decryptAccess(owner, latest)
			return access, err == nil
		},
	})
	if err != nil {
		return FreshToken{}, err
	}
	if res.Adopted {
		return FreshToken{Outcome: TokenAdopted, Stored: latest, AccessToken: res.AdoptedAccess, ExpiresAt: latest.ExpiresAt}, nil
	}
	fresh := FreshToken{
		Outcome:      TokenRotated,
		Stored:       latest,
		AccessToken:  res.Token.AccessToken,
		RefreshToken: res.Token.RefreshToken,
		ExpiresAt:    sql.NullTime{Time: r.expiresAt(res.Token), Valid: true},
	}
	if res.Persisted != nil {
		fresh.Stored = StoredToken{Access: res.Persisted.Access, Refresh: res.Persisted.NullRefresh(), ExpiresAt: res.Persisted.NullExpiresAt()}
		fresh.ExpiresAt = fresh.Stored.ExpiresAt
	}
	return fresh, nil
}

// isFresh reports whether the stored access token outlives margin. A missing
// token or expiry is never fresh.
func (r *Refresher) isFresh(token StoredToken, margin time.Duration) bool {
	return token.Access != "" && token.ExpiresAt.Valid && r.now().Before(token.ExpiresAt.Time.Add(-margin))
}

func (r *Refresher) decryptAccess(owner TokenOwner, token StoredToken) (string, error) {
	access, err := crypto.DecryptWithDomain(token.Access, r.cfg.EncryptionKey, crypto.DomainOAuthAccessToken)
	if err != nil {
		return "", fmt.Errorf("%w: %s access token: %w", ErrStoredTokenDecrypt, owner.Label, err)
	}
	return access, nil
}

func (r *Refresher) decryptRefresh(owner TokenOwner, token StoredToken) (string, error) {
	if token.Refresh.String == "" {
		return "", fmt.Errorf("%w: %s", ErrNoRefreshToken, owner.Label)
	}
	refresh, err := crypto.DecryptWithDomain(token.Refresh.String, r.cfg.EncryptionKey, crypto.DomainOAuthRefreshToken)
	if err != nil {
		return "", fmt.Errorf("%w: %s refresh token: %w", ErrStoredTokenDecrypt, owner.Label, err)
	}
	return refresh, nil
}

func sameSecret(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
