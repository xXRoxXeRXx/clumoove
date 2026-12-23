package config

import (
	"testing"
	"time"
)

func mapEnv(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestLoadAPIDefaultsAndOverrides(t *testing.T) {
	cfg, err := LoadAPI(mapEnv(map[string]string{
		"ENCRYPTION_SECRET_KEY": "enc-secret-key-at-least-32-bytes-long",
		"JWT_SECRET_KEY":        "jwt-secret-key-at-least-32-bytes-long",
	}))
	if err != nil {
		t.Fatalf("LoadAPI() error = %v", err)
	}
	if cfg.DatabaseURL != DefaultDatabaseURL || !cfg.DatabaseURLDefaulted {
		t.Fatalf("DatabaseURL = (%q, %t), want default", cfg.DatabaseURL, cfg.DatabaseURLDefaulted)
	}
	if cfg.RedisURL != DefaultRedisURL {
		t.Fatalf("RedisURL = %q, want %q", cfg.RedisURL, DefaultRedisURL)
	}
	if cfg.Port != DefaultAPIPort {
		t.Fatalf("Port = %q, want %q", cfg.Port, DefaultAPIPort)
	}
	if cfg.TrustedProxy {
		t.Fatal("TrustedProxy = true, want false by default")
	}
	if cfg.AllowInsecureHTTPCookies {
		t.Fatal("AllowInsecureHTTPCookies = true, want false by default")
	}
	if cfg.IndexingTimeout != DefaultIndexingTimeout {
		t.Fatalf("IndexingTimeout = %v, want %v", cfg.IndexingTimeout, DefaultIndexingTimeout)
	}

	cfg, err = LoadAPI(mapEnv(map[string]string{
		"ALLOW_INSECURE_HTTP_COOKIES": "1",
		"DATABASE_URL":                "postgres://db.example/clumoove",
		"REDIS_URL":                   "redis://redis.example:6379",
		"REDIS_PASSWORD":              "secret",
		"ENCRYPTION_SECRET_KEY":       "enc-secret-key-at-least-32-bytes-long",
		"JWT_SECRET_KEY":              "jwt-secret-key-at-least-32-bytes-long",
		"PORT":                        "9090",
		"TRUSTED_PROXY":               "true",
		"INDEXING_TIMEOUT_MINUTES":    "15",
		"MICROSOFT_OAUTH_TENANT":      "consumers",
	}))
	if err != nil {
		t.Fatalf("LoadAPI(configured) error = %v", err)
	}
	if cfg.DatabaseURL != "postgres://db.example/clumoove" || cfg.DatabaseURLDefaulted {
		t.Fatalf("DatabaseURL = (%q, %t), want configured", cfg.DatabaseURL, cfg.DatabaseURLDefaulted)
	}
	if cfg.RedisPassword != "secret" || cfg.Port != "9090" || !cfg.TrustedProxy || !cfg.AllowInsecureHTTPCookies || cfg.IndexingTimeout != 15*time.Minute || cfg.MicrosoftOAuthTenant != "consumers" {
		t.Fatalf("LoadAPI(configured) = %+v, unexpected values", cfg)
	}
}

func TestLoadAPIValidatesKeysAndTimeout(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "missing encryption key",
			env:  map[string]string{"JWT_SECRET_KEY": "jwt-secret-key-at-least-32-bytes-long"},
		},
		{
			name: "missing jwt secret",
			env:  map[string]string{"ENCRYPTION_SECRET_KEY": "enc-secret-key-at-least-32-bytes-long"},
		},
		{
			name: "equal keys",
			env: map[string]string{
				"ENCRYPTION_SECRET_KEY": "same-secret-key-at-least-32-bytes-long",
				"JWT_SECRET_KEY":        "same-secret-key-at-least-32-bytes-long",
			},
		},
		{
			name: "short jwt secret",
			env: map[string]string{
				"ENCRYPTION_SECRET_KEY": "enc-secret-key-at-least-32-bytes-long",
				"JWT_SECRET_KEY":        "short",
			},
		},
		{
			name: "invalid indexing timeout",
			env: map[string]string{
				"ENCRYPTION_SECRET_KEY":    "enc-secret-key-at-least-32-bytes-long",
				"JWT_SECRET_KEY":           "jwt-secret-key-at-least-32-bytes-long",
				"INDEXING_TIMEOUT_MINUTES": "0",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadAPI(mapEnv(tc.env)); err == nil {
				t.Fatalf("LoadAPI(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestLoadWorkerDefaultsAndBounds(t *testing.T) {
	cfg, err := LoadWorker(mapEnv(map[string]string{
		"ENCRYPTION_SECRET_KEY": "enc-secret",
	}))
	if err != nil {
		t.Fatalf("LoadWorker() error = %v", err)
	}
	if cfg.MaxThreads != DefaultWorkerMaxThreads || cfg.MaxBackupPackWriters != DefaultMaxBackupPackWriters || cfg.MaxRestorePackReaders != DefaultMaxRestorePackReaders {
		t.Fatalf("LoadWorker() defaults = %+v", cfg)
	}
	if _, err := LoadWorker(mapEnv(map[string]string{
		"ENCRYPTION_SECRET_KEY": "enc-secret",
		"MAX_THREADS":           "257",
	})); err == nil {
		t.Fatal("LoadWorker() accepted MAX_THREADS=257")
	}
}
