// Package providerconn centralizes turning stored connection credentials into
// an initialized storage provider: domain-separated decryption, optional OAuth
// token refresh, MEGA session decoding with deterministic MasterKey zeroing,
// and provider factory invocation.
package providerconn

import (
	"context"
	"errors"
	"fmt"

	"backend/internal/crypto"
	"backend/internal/megasecret"
	"backend/internal/oauth"
	"backend/internal/storage"
)

// Stage sentinel errors allow callers to distinguish which step failed without
// parsing error strings.
var (
	ErrInvalidProvider     = errors.New("invalid storage provider")
	ErrDecryptCredential   = errors.New("decrypt provider credential")
	ErrRefreshOAuth        = errors.New("refresh provider OAuth token")
	ErrDecodeMegaSession   = errors.New("decode provider MEGA session")
	ErrCreateProvider      = errors.New("create storage provider")
	ErrUnsupportedProvider = errors.New("provider does not support requested operations")
)

// ProviderFactory constructs a storage.StorageProvider from resolved credentials.
type ProviderFactory func(ctx context.Context, provider, urlStr, username, password string, opts ...storage.ProviderOption) (storage.StorageProvider, error)

// TypedProviderFactory constructs a caller-narrowed provider interface T from
// resolved credentials.
type TypedProviderFactory[T any] func(ctx context.Context, provider, urlStr, username, password string, opts ...storage.ProviderOption) (T, error)

// OAuthRefreshFunc refreshes an OAuth access token using the decrypted current
// access token and returns the fresh plaintext access token.
type OAuthRefreshFunc func(ctx context.Context, currentAccessToken string) (string, error)

// Spec describes the stored or resolved credentials needed to instantiate a
// storage provider.
type Spec struct {
	Provider string
	URL      string
	Username string

	// PasswordEncrypted is decrypted with crypto.ConnectionCredentialDomain(oauth.UsesOAuth(Provider, URL))
	// unless PlaintextPassword is non-empty.
	PasswordEncrypted string
	// PlaintextPassword, when non-empty, is used directly without decrypting
	// PasswordEncrypted.
	PlaintextPassword string
	// IgnoreDecryptError, when true, treats a PasswordEncrypted decryption
	// failure as an empty password (allowing a subsequent OAuth refresh to recover).
	IgnoreDecryptError bool

	// RefreshOAuth, when non-nil, is invoked after decrypting PasswordEncrypted
	// to obtain a fresh OAuth access token before provider construction.
	RefreshOAuth OAuthRefreshFunc

	// SessionTokenRefresher, when non-nil and oauth.UsesOAuth(Provider, URL) is
	// true, is forwarded via storage.WithOAuthTokenRefresher so long-lived
	// sessions (such as Gmail/Outlook IMAP XOAUTH2) can refresh expired access
	// tokens mid-session without aborting the operation.
	SessionTokenRefresher func(ctx context.Context, force bool) (string, error)

	// MegaSessionIDEncrypted and MegaMasterKeyEncrypted are decoded via
	// megasecret.DecodeProviderMegaSession when Provider == "mega" and
	// MegaSession is not already populated.
	MegaSessionIDEncrypted string
	MegaMasterKeyEncrypted string
	// MegaSession, when populated, is copied and passed via
	// storage.WithProviderMegaSession instead of decoding the encrypted fields.
	// The internal copy's MasterKey is zeroed before Open/OpenWith returns.
	MegaSession storage.MegaSession

	// Options are extra storage.ProviderOption values forwarded to the factory.
	Options []storage.ProviderOption
}

// Connector owns credential decryption, optional OAuth refresh coordination,
// MEGA session decoding and deterministic MasterKey zeroing, and storage
// provider instantiation behind one small interface.
type Connector struct {
	encryptionKey string
	factory       ProviderFactory
}

// New creates a Connector backed by encryptionKey and an optional factory
// (defaulting to storage.NewProvider when nil).
func New(encryptionKey string, factory ProviderFactory) *Connector {
	return &Connector{
		encryptionKey: encryptionKey,
		factory:       factory,
	}
}

// Open decrypts credentials, runs optional OAuth refresh, decodes and zeros any
// MEGA session material, and instantiates a storage.StorageProvider.
func (c *Connector) Open(ctx context.Context, spec Spec) (storage.StorageProvider, error) {
	return OpenWith[storage.StorageProvider](ctx, c, spec, nil)
}

// OpenWith performs the same credential, OAuth, and MEGA session lifecycle as
// Connector.Open, instantiating a narrowed provider type T. When factory is
// non-nil, it is called instead of c's default factory; otherwise c's factory
// (or storage.NewProvider) is used and the result is asserted to T (closing it
// on mismatch).
func OpenWith[T any](ctx context.Context, c *Connector, spec Spec, factory TypedProviderFactory[T]) (T, error) {
	var zero T
	if !storage.IsValidProvider(spec.Provider) {
		return zero, fmt.Errorf("%w: %q", ErrInvalidProvider, spec.Provider)
	}
	var encryptionKey string
	if c != nil {
		encryptionKey = c.encryptionKey
	}

	var password string
	defer crypto.ZeroString(&password)

	if spec.PlaintextPassword != "" {
		password = spec.PlaintextPassword
	} else if spec.PasswordEncrypted != "" {
		plain, err := crypto.DecryptBytesWithDomain(spec.PasswordEncrypted, encryptionKey, crypto.ConnectionCredentialDomain(oauth.UsesOAuth(spec.Provider, spec.URL)))
		if err != nil {
			if !spec.IgnoreDecryptError {
				return zero, fmt.Errorf("%w: %w", ErrDecryptCredential, err)
			}
		} else {
			password = string(plain)
			clear(plain)
		}
	}

	if spec.RefreshOAuth != nil {
		refreshed, err := spec.RefreshOAuth(ctx, password)
		if err != nil {
			return zero, fmt.Errorf("%w: %w", ErrRefreshOAuth, err)
		}
		if refreshed != password {
			crypto.ZeroString(&password)
			password = refreshed
		}
	}

	var megaSession storage.MegaSession
	if spec.Provider == "mega" {
		if spec.MegaSession.ID != "" || len(spec.MegaSession.MasterKey) > 0 {
			megaSession = storage.MegaSession{
				ID:        spec.MegaSession.ID,
				MasterKey: append([]byte(nil), spec.MegaSession.MasterKey...),
			}
		} else {
			var err error
			megaSession, err = megasecret.DecodeProviderMegaSession(spec.Provider, spec.MegaSessionIDEncrypted, spec.MegaMasterKeyEncrypted, encryptionKey)
			if err != nil {
				return zero, fmt.Errorf("%w: %w", ErrDecodeMegaSession, err)
			}
		}
		defer clear(megaSession.MasterKey)
	}

	opts := make([]storage.ProviderOption, 0, len(spec.Options)+2)
	if spec.Provider == "mega" {
		opts = append(opts, storage.WithProviderMegaSession(megaSession))
	}
	if spec.SessionTokenRefresher != nil && oauth.UsesOAuth(spec.Provider, spec.URL) {
		opts = append(opts, storage.WithOAuthTokenRefresher(spec.SessionTokenRefresher))
	}
	opts = append(opts, spec.Options...)

	if factory == nil {
		rawFactory := storage.NewProvider
		if c != nil && c.factory != nil {
			rawFactory = c.factory
		}
		factory = func(fCtx context.Context, provider, urlStr, username, pass string, fOpts ...storage.ProviderOption) (T, error) {
			rawClient, err := rawFactory(fCtx, provider, urlStr, username, pass, fOpts...)
			if err != nil {
				return zero, err
			}
			typed, ok := any(rawClient).(T)
			if !ok {
				if rawClient != nil {
					_ = rawClient.Close()
				}
				return zero, fmt.Errorf("%w: provider %q", ErrUnsupportedProvider, provider)
			}
			return typed, nil
		}
	}

	client, err := factory(ctx, spec.Provider, spec.URL, spec.Username, password, opts...)
	clear(megaSession.MasterKey)
	crypto.ZeroString(&password)
	if err != nil {
		if errors.Is(err, ErrUnsupportedProvider) {
			return zero, err
		}
		return zero, fmt.Errorf("%w: %w", ErrCreateProvider, err)
	}
	return client, nil
}
