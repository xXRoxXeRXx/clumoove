package config

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"backend/internal/oauth"
)

const (
	DefaultAPIPort = "8000"

	// DefaultWorkerMaxThreads matches the maximum selectable threads per
	// migration in the UI slider; per-migration concurrency is still bounded by
	// its own setting.
	DefaultWorkerMaxThreads = 16
	// MaxWorkerThreadsCeiling bounds MAX_THREADS so a typo cannot size huge channels.
	MaxWorkerThreadsCeiling = 256

	DefaultMaxBackupPackWriters  = 1
	MaxBackupPackWritersCeiling  = 4
	DefaultMaxRestorePackReaders = 1
	MaxRestorePackReadersCeiling = 4

	MinJWTSecretBytes = 32
	// MinEncryptionKeyBytes is recommended, not enforced; see KeyWarnings.
	MinEncryptionKeyBytes = 32

	maxTrustedProxyHops = 10
)

// Runtime holds process configuration shared by both the API and worker binaries.
type Runtime struct {
	DatabaseURL          string
	DatabaseURLDefaulted bool
	RedisURL             string
	RedisPassword        string
	EncryptionKey        string
	IndexingTimeout      time.Duration
}

// API holds startup configuration for the API gateway process.
type API struct {
	Runtime
	JWTSecret    string
	Port         string
	TrustedProxy bool
	// TrustedProxyHops is the number of trusted proxies that append to
	// X-Forwarded-For before a request reaches the API; 0 when none is trusted.
	TrustedProxyHops int
	// AllowInsecureHTTPCookies permits session cookies without the Secure
	// attribute on requests that arrive over plain HTTP.
	AllowInsecureHTTPCookies bool
	// MicrosoftOAuthTenant is the Microsoft sign-in tenant for OneDrive and
	// SharePoint.
	MicrosoftOAuthTenant string
}

// Worker holds startup configuration for the background worker process.
type Worker struct {
	Runtime
	MaxThreads            int
	MaxBackupPackWriters  int
	MaxRestorePackReaders int
}

// ValidateAPIKeys enforces key presence, minimum JWT secret length, and strict
// segregation between ENCRYPTION_SECRET_KEY and JWT_SECRET_KEY.
func ValidateAPIKeys(encryptionKey, jwtSecret string) error {
	if encryptionKey == "" {
		return errors.New("encryption_key_missing")
	}
	if jwtSecret == "" {
		return errors.New("jwt_key_missing")
	}
	if subtle.ConstantTimeCompare([]byte(encryptionKey), []byte(jwtSecret)) == 1 {
		return errors.New("keys_equal")
	}
	if len(jwtSecret) < MinJWTSecretBytes {
		return errors.New("jwt_key_too_short")
	}
	return nil
}

// publishedKeys were shipped as defaults in the CasaOS and TrueNAS manifests and
// are therefore public.
var publishedKeys = map[string]bool{
	"enc_casaos_clumoove_encryption_key_v1_32b":      true,
	"jwt_casaos_clumoove_jwt_signing_key_32bytes_v1": true,
	"clumoove_32_byte_aes_encryption_key_default":    true,
	"clumoove_32_byte_jwt_signing_key_default":       true,
}

// KeyWarnings reports weak or publicly known keys. It deliberately does not
// refuse startup: an existing installation cannot replace its encryption key
// without losing access to stored credentials. jwtSecret may be empty in
// processes that do not sign tokens.
func KeyWarnings(encryptionKey, jwtSecret string) []string {
	var warnings []string
	if publishedKeys[encryptionKey] {
		warnings = append(warnings, "ENCRYPTION_SECRET_KEY is a publicly known default")
	} else if len(encryptionKey) < MinEncryptionKeyBytes {
		warnings = append(warnings, "ENCRYPTION_SECRET_KEY is shorter than 32 bytes")
	}
	if publishedKeys[jwtSecret] {
		warnings = append(warnings, "JWT_SECRET_KEY is a publicly known default; replace it now, users only have to sign in again")
	}
	return warnings
}

// parseTrustedProxyHops accepts "true" (one proxy) or the number of trusted
// proxies. Anything else trusts none.
func parseTrustedProxyHops(raw string) int {
	if strings.EqualFold(raw, "true") {
		return 1
	}
	hops, err := strconv.Atoi(raw)
	if err != nil || hops < 0 || hops > maxTrustedProxyHops {
		return 0
	}
	return hops
}

// LoadRuntime parses and validates the environment variables shared by the API
// and worker entrypoints.
func LoadRuntime(getenv func(string) string) (Runtime, error) {
	databaseURL, databaseURLDefaulted := DatabaseURL(getenv("DATABASE_URL"))
	redisURL, _ := RedisURL(getenv("REDIS_URL"))
	encryptionKey := getenv("ENCRYPTION_SECRET_KEY")
	if encryptionKey == "" {
		return Runtime{}, errors.New("ENCRYPTION_SECRET_KEY is required")
	}
	indexingTimeout, err := IndexingTimeout(getenv("INDEXING_TIMEOUT_MINUTES"))
	if err != nil {
		return Runtime{}, err
	}
	return Runtime{
		DatabaseURL:          databaseURL,
		DatabaseURLDefaulted: databaseURLDefaulted,
		RedisURL:             redisURL,
		RedisPassword:        getenv("REDIS_PASSWORD"),
		EncryptionKey:        encryptionKey,
		IndexingTimeout:      indexingTimeout,
	}, nil
}

// LoadAPI parses and validates the API gateway's startup configuration.
func LoadAPI(getenv func(string) string) (API, error) {
	jwtSecret := getenv("JWT_SECRET_KEY")
	if err := ValidateAPIKeys(getenv("ENCRYPTION_SECRET_KEY"), jwtSecret); err != nil {
		return API{}, err
	}
	runtimeCfg, err := LoadRuntime(getenv)
	if err != nil {
		return API{}, err
	}
	port := getenv("PORT")
	if port == "" {
		port = DefaultAPIPort
	}
	trustedProxyHops := parseTrustedProxyHops(getenv("TRUSTED_PROXY"))
	allowInsecureHTTPCookies := getenv("ALLOW_INSECURE_HTTP_COOKIES")
	microsoftTenant, err := oauth.ParseMicrosoftTenant(getenv("MICROSOFT_OAUTH_TENANT"))
	if err != nil {
		return API{}, fmt.Errorf("MICROSOFT_OAUTH_TENANT %w", err)
	}
	return API{
		Runtime:                  runtimeCfg,
		JWTSecret:                jwtSecret,
		Port:                     port,
		TrustedProxy:             trustedProxyHops > 0,
		TrustedProxyHops:         trustedProxyHops,
		MicrosoftOAuthTenant:     microsoftTenant,
		AllowInsecureHTTPCookies: allowInsecureHTTPCookies == "1" || strings.EqualFold(allowInsecureHTTPCookies, "true"),
	}, nil
}

// LoadWorker parses and validates the worker process's startup configuration.
func LoadWorker(getenv func(string) string) (Worker, error) {
	runtimeCfg, err := LoadRuntime(getenv)
	if err != nil {
		return Worker{}, err
	}
	maxThreads, err := intSetting(getenv, "MAX_THREADS", DefaultWorkerMaxThreads, 1, MaxWorkerThreadsCeiling)
	if err != nil {
		return Worker{}, err
	}
	maxBackupPackWriters, err := intSetting(getenv, "MAX_BACKUP_PACK_WRITERS", DefaultMaxBackupPackWriters, 1, MaxBackupPackWritersCeiling)
	if err != nil {
		return Worker{}, err
	}
	maxRestorePackReaders, err := intSetting(getenv, "MAX_RESTORE_PACK_READERS", DefaultMaxRestorePackReaders, 1, MaxRestorePackReadersCeiling)
	if err != nil {
		return Worker{}, err
	}
	return Worker{
		Runtime:               runtimeCfg,
		MaxThreads:            maxThreads,
		MaxBackupPackWriters:  maxBackupPackWriters,
		MaxRestorePackReaders: maxRestorePackReaders,
	}, nil
}

// intSetting reads an optional integer setting, returning def when unset and
// an error naming the setting when it is not an integer within [min, max].
func intSetting(getenv func(string) string, name string, def, min, max int) (int, error) {
	value := getenv(name)
	if value == "" {
		return def, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < min || parsed > max {
		return 0, fmt.Errorf("%s must be an integer between %d and %d", name, min, max)
	}
	return parsed, nil
}
