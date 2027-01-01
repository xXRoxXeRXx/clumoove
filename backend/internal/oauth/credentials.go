package oauth

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"backend/internal/crypto"
)

// credentialCacheTTL bounds how long the credential cache (which only ever
// holds ciphertext) is considered fresh before it is lazily reloaded from the
// loader. It deliberately trades up to 30s of staleness for very low database
// load. The API invalidates its own cache immediately on write.
const credentialCacheTTL = 30 * time.Second

// Credentials holds the administrator-managed client identity for one provider.
// ClientSecretEnc stays AES-GCM encrypted until the moment it is used.
type Credentials struct {
	ClientID        string
	ClientSecretEnc string
}

// CredentialLoader returns every configured provider in a single call. It is the
// sole source of truth for client credentials and must never return plaintext
// secrets — only ciphertext.
type CredentialLoader func() (map[string]Credentials, error)

// cacheEntry is an immutable snapshot of the credential state. The cache holds a
// pointer to it so readers can load it with a single atomic operation and never
// observe a partially written map.
type cacheEntry struct {
	data     map[string]Credentials
	loadedAt time.Time
	err      error
}

// CredentialSource loads, caches (as ciphertext), and decrypts OAuth provider
// client credentials and executes OAuth HTTP flows against provider endpoints.
// Construct one at process startup and inject it into OAuth consumers; a nil
// *CredentialSource is safe to call and reports all providers as unconfigured.
type CredentialSource struct {
	loader     CredentialLoader
	key        string
	cache      atomic.Pointer[cacheEntry]
	reloadMu   sync.Mutex
	httpClient *http.Client
	configs    map[string]ProviderConfig
}

// NewCredentialSource builds a CredentialSource backed by loader and the AES
// encryptionKey (ENCRYPTION_SECRET_KEY) used to decrypt client secrets at the
// moment of use.
func NewCredentialSource(loader CredentialLoader, encryptionKey string, opts ...CredentialSourceOption) *CredentialSource {
	source := newCredentialSourceWithClient(loader, encryptionKey, nil, providerConfigs)
	for _, opt := range opts {
		opt(source)
	}
	return source
}

// WithProviderConfigForTest overrides one provider's OAuth endpoints/scopes on
// a CredentialSource copy without mutating global defaults.
func WithProviderConfigForTest(provider string, cfg ProviderConfig) CredentialSourceOption {
	return func(s *CredentialSource) {
		configs := make(map[string]ProviderConfig, len(s.configs)+1)
		for k, v := range s.configs {
			configs[k] = v
		}
		configs[provider] = cfg
		s.configs = configs
	}
}

func newCredentialSourceWithClient(loader CredentialLoader, encryptionKey string, httpClient *http.Client, configs map[string]ProviderConfig) *CredentialSource {
	if configs == nil {
		configs = providerConfigs
	}
	return &CredentialSource{
		loader:     loader,
		key:        encryptionKey,
		httpClient: wrapOAuthHTTPClient(httpClient),
		configs:    configs,
	}
}

// Invalidate marks the cache as stale so the next read reloads from the loader.
// It stores a fresh empty snapshot rather than mutating the current one, which
// avoids a lost-update window where a concurrent reload could be clobbered by a
// stale copy. It is safe to call from any goroutine or on a nil receiver.
func (s *CredentialSource) Invalidate() {
	if s == nil {
		return
	}
	s.cache.Store(&cacheEntry{})
}

// get returns the current cache snapshot, reloading it from the loader when the
// cached value is missing or older than credentialCacheTTL. It is safe for
// concurrent use by many goroutines without an RWMutex: readers only ever
// atomically load the pointer; the single reloadMu-guarded writer uses
// double-checked locking so it never clobbers a fresh snapshot.
func (s *CredentialSource) get() cacheEntry {
	if s == nil {
		return cacheEntry{}
	}
	if p := s.cache.Load(); p != nil {
		entry := *p
		if !entry.loadedAt.IsZero() && time.Since(entry.loadedAt) < credentialCacheTTL {
			return entry
		}
	}
	return s.reload()
}

func (s *CredentialSource) reload() cacheEntry {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	// Double-checked: another goroutine may have refreshed the cache between
	// our unlocked peek and acquiring the lock.
	if p := s.cache.Load(); p != nil {
		entry := *p
		if !entry.loadedAt.IsZero() && time.Since(entry.loadedAt) < credentialCacheTTL {
			return entry
		}
	}

	if s.loader == nil {
		entry := cacheEntry{loadedAt: time.Now()}
		s.cache.Store(&entry)
		return entry
	}

	data, err := s.loader()
	entry := cacheEntry{data: data, err: err, loadedAt: time.Now()}
	s.cache.Store(&entry)
	return entry
}

// credentialProviderKey maps OAuth providers that share an app registration to
// their stored credential key in instance_oauth_providers.
func credentialProviderKey(provider string) string {
	switch provider {
	case "sharepoint", "outlook":
		return "onedrive"
	case "gmail":
		return "google"
	default:
		return provider
	}
}

// clientID returns the configured client ID, or an error if the provider is not
// configured or the loader failed.
func (s *CredentialSource) clientID(provider string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("oauth credentials are not configured")
	}
	entry := s.get()
	if entry.err != nil {
		return "", fmt.Errorf("oauth credentials are not configured")
	}
	c, ok := entry.data[credentialProviderKey(provider)]
	if !ok {
		return "", fmt.Errorf("oauth provider %s is not configured", provider)
	}
	return c.ClientID, nil
}

// clientSecret decrypts the configured client secret at the moment of use. The
// plaintext is never retained beyond the caller's scope.
func (s *CredentialSource) clientSecret(provider string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("oauth credentials are not configured")
	}
	entry := s.get()
	if entry.err != nil {
		return "", fmt.Errorf("oauth credentials are not configured")
	}
	c, ok := entry.data[credentialProviderKey(provider)]
	if !ok || c.ClientSecretEnc == "" {
		return "", fmt.Errorf("oauth provider %s is not configured", provider)
	}
	return crypto.DecryptWithDomain(c.ClientSecretEnc, s.key, crypto.DomainOAuthClientSecret)
}

// ConfiguredProviders returns the set of OAuth provider keys that have both a
// client ID and secret configured. Every known provider is represented (false
// when not configured), so the result is stable regardless of loader errors.
func (s *CredentialSource) ConfiguredProviders() map[string]bool {
	entry := s.get()
	result := make(map[string]bool, len(providerNames))
	for name := range providerNames {
		// A nil snapshot map is safe to read and yields zero-value Credentials.
		c := entry.data[credentialProviderKey(name)]
		result[name] = c.ClientID != "" && c.ClientSecretEnc != ""
	}
	return result
}
