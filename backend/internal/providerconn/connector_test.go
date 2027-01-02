package providerconn_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"testing"

	"backend/internal/crypto"
	"backend/internal/providerconn"
	"backend/internal/storage"
)

type stubProvider struct {
	storage.StorageProvider
	closed bool
}

func (s *stubProvider) Close() error {
	s.closed = true
	return nil
}

func TestConnectorOpenDecryptsByProviderDomain(t *testing.T) {
	const key = "test-encryption-secret-key-32bytes"

	tests := []struct {
		name     string
		provider string
		url      string
		domain   string
		secret   string
	}{
		{
			name:     "standard provider uses password domain",
			provider: "webdav",
			url:      "https://example.test",
			domain:   crypto.DomainProviderPassword,
			secret:   "s3cr3t-pass",
		},
		{
			name:     "oauth provider uses oauth access token domain",
			provider: "google",
			url:      "oauth://google",
			domain:   crypto.DomainOAuthAccessToken,
			secret:   "ya29.access-token",
		},
		{
			name:     "gmail oauth uses oauth access token domain",
			provider: "gmail",
			url:      "oauth://gmail",
			domain:   crypto.DomainOAuthAccessToken,
			secret:   "ya29.gmail-access-token",
		},
		{
			name:     "gmail app password uses password domain",
			provider: "gmail",
			url:      "imaps://imap.gmail.com:993",
			domain:   crypto.DomainProviderPassword,
			secret:   "abcd efgh ijkl mnop",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			enc, err := crypto.EncryptWithDomain(tc.secret, key, tc.domain)
			if err != nil {
				t.Fatalf("encrypt secret: %v", err)
			}

			var gotProvider, gotURL, gotUser, gotPass string
			stub := &stubProvider{}
			conn := providerconn.New(key, func(_ context.Context, provider, urlStr, username, password string, _ ...storage.ProviderOption) (storage.StorageProvider, error) {
				gotProvider = provider
				gotURL = urlStr
				gotUser = username
				gotPass = password
				return stub, nil
			})

			client, err := conn.Open(context.Background(), providerconn.Spec{
				Provider:          tc.provider,
				URL:               tc.url,
				Username:          "alice",
				PasswordEncrypted: enc,
			})
			if err != nil {
				t.Fatalf("Open returned error: %v", err)
			}
			if client != stub {
				t.Fatalf("expected stub provider, got %T", client)
			}
			if gotProvider != tc.provider || gotURL != tc.url || gotUser != "alice" || gotPass != tc.secret {
				t.Fatalf("factory args = (%q, %q, %q, %q), want (%q, %q, %q, %q)",
					gotProvider, gotURL, gotUser, gotPass, tc.provider, tc.url, "alice", tc.secret)
			}
		})
	}
}

func TestConnectorOpenRejectsWrongDomainOrCorruptCiphertext(t *testing.T) {
	const key = "test-encryption-secret-key-32bytes"
	// Encrypt with password domain, then try to open as an OAuth provider.
	wrongDomainEnc, err := crypto.EncryptWithDomain("token", key, crypto.DomainProviderPassword)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	factoryCalled := false
	conn := providerconn.New(key, func(context.Context, string, string, string, string, ...storage.ProviderOption) (storage.StorageProvider, error) {
		factoryCalled = true
		return &stubProvider{}, nil
	})

	_, err = conn.Open(context.Background(), providerconn.Spec{
		Provider:          "google",
		URL:               "https://drive.google.com",
		Username:          "alice",
		PasswordEncrypted: wrongDomainEnc,
	})
	if !errors.Is(err, providerconn.ErrDecryptCredential) {
		t.Fatalf("expected ErrDecryptCredential, got %v", err)
	}
	if factoryCalled {
		t.Fatal("factory should not be called when credential decryption fails")
	}
}

func TestConnectorOpenRejectsInvalidProvider(t *testing.T) {
	const key = "test-encryption-secret-key-32bytes"
	factoryCalled := false
	conn := providerconn.New(key, func(context.Context, string, string, string, string, ...storage.ProviderOption) (storage.StorageProvider, error) {
		factoryCalled = true
		return &stubProvider{}, nil
	})

	_, err := conn.Open(context.Background(), providerconn.Spec{
		Provider: "not-a-real-provider",
		URL:      "https://example.test",
	})
	if !errors.Is(err, providerconn.ErrInvalidProvider) {
		t.Fatalf("expected ErrInvalidProvider, got %v", err)
	}
	if factoryCalled {
		t.Fatal("factory must not be called for an invalid provider")
	}
}

func TestConnectorOpenRefreshesOAuthToken(t *testing.T) {
	const key = "test-encryption-secret-key-32bytes"
	enc, err := crypto.EncryptWithDomain("stale-access-token", key, crypto.DomainOAuthAccessToken)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	var seenCurrent, gotPassword string
	conn := providerconn.New(key, func(_ context.Context, _, _, _, password string, _ ...storage.ProviderOption) (storage.StorageProvider, error) {
		gotPassword = password
		return &stubProvider{}, nil
	})

	_, err = conn.Open(context.Background(), providerconn.Spec{
		Provider:          "dropbox",
		URL:               "https://api.dropboxapi.com",
		Username:          "alice",
		PasswordEncrypted: enc,
		RefreshOAuth: func(_ context.Context, currentAccess string) (string, error) {
			seenCurrent = currentAccess
			return "fresh-access-token", nil
		},
	})
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	if seenCurrent != "stale-access-token" {
		t.Fatalf("RefreshOAuth received %q, want %q", seenCurrent, "stale-access-token")
	}
	if gotPassword != "fresh-access-token" {
		t.Fatalf("factory received %q, want %q", gotPassword, "fresh-access-token")
	}
}

func TestConnectorOpenPropagatesOAuthRefreshError(t *testing.T) {
	const key = "test-encryption-secret-key-32bytes"
	enc, err := crypto.EncryptWithDomain("stale-access-token", key, crypto.DomainOAuthAccessToken)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	refreshErr := errors.New("oauth upstream unavailable")
	factoryCalled := false
	conn := providerconn.New(key, func(context.Context, string, string, string, string, ...storage.ProviderOption) (storage.StorageProvider, error) {
		factoryCalled = true
		return &stubProvider{}, nil
	})

	_, err = conn.Open(context.Background(), providerconn.Spec{
		Provider:          "dropbox",
		URL:               "https://api.dropboxapi.com",
		Username:          "alice",
		PasswordEncrypted: enc,
		RefreshOAuth: func(context.Context, string) (string, error) {
			return "", refreshErr
		},
	})
	if !errors.Is(err, providerconn.ErrRefreshOAuth) || !errors.Is(err, refreshErr) {
		t.Fatalf("expected ErrRefreshOAuth wrapping %v, got %v", refreshErr, err)
	}
	if factoryCalled {
		t.Fatal("factory must not be called when OAuth refresh fails")
	}
}

func encryptMegaSessionForTest(t *testing.T, key, sessionID string, masterKey []byte) (string, string) {
	t.Helper()
	sidEnc, err := crypto.EncryptWithDomain(sessionID, key, crypto.DomainMegaSessionID)
	if err != nil {
		t.Fatalf("encrypt mega session id: %v", err)
	}
	mkEnc, err := crypto.EncryptWithDomain(base64.StdEncoding.EncodeToString(masterKey), key, crypto.DomainMegaMasterKey)
	if err != nil {
		t.Fatalf("encrypt mega master key: %v", err)
	}
	return sidEnc, mkEnc
}

func TestConnectorOpenDecodesAndZerosMegaMasterKey(t *testing.T) {
	const key = "test-encryption-secret-key-32bytes"
	wantKey := []byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef}
	sidEnc, mkEnc := encryptMegaSessionForTest(t, key, "mega-sid-123", wantKey)

	tests := []struct {
		name       string
		factoryErr error
	}{
		{name: "zeros master key after successful provider creation"},
		{name: "zeros master key after failed provider creation", factoryErr: errors.New("dial failed")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var capturedOpts []storage.ProviderOption
			var seenDuringCall storage.MegaSession

			conn := providerconn.New(key, func(_ context.Context, _, _, _, _ string, opts ...storage.ProviderOption) (storage.StorageProvider, error) {
				capturedOpts = append([]storage.ProviderOption(nil), opts...)
				var applied storage.ProviderOptions
				for _, opt := range opts {
					opt(&applied)
				}
				seenDuringCall = applied.MegaSession
				if tc.factoryErr != nil {
					return nil, tc.factoryErr
				}
				return &stubProvider{}, nil
			})

			_, err := conn.Open(context.Background(), providerconn.Spec{
				Provider:               "mega",
				URL:                    "https://g.api.mega.co.nz",
				Username:               "alice@example.test",
				MegaSessionIDEncrypted: sidEnc,
				MegaMasterKeyEncrypted: mkEnc,
			})
			if tc.factoryErr != nil {
				if !errors.Is(err, providerconn.ErrCreateProvider) || !errors.Is(err, tc.factoryErr) {
					t.Fatalf("expected ErrCreateProvider wrapping %v, got %v", tc.factoryErr, err)
				}
			} else if err != nil {
				t.Fatalf("Open returned error: %v", err)
			}

			if seenDuringCall.ID != "mega-sid-123" || !bytes.Equal(seenDuringCall.MasterKey, wantKey) {
				t.Fatalf("during factory call got session = (%q, %x), want (%q, %x)",
					seenDuringCall.ID, seenDuringCall.MasterKey, "mega-sid-123", wantKey)
			}

			// Re-applying the captured ProviderOption after Open returns must
			// yield an all-zero MasterKey because the underlying slice was cleared.
			var afterReturn storage.ProviderOptions
			for _, opt := range capturedOpts {
				opt(&afterReturn)
			}
			for i, b := range afterReturn.MegaSession.MasterKey {
				if b != 0 {
					t.Fatalf("MasterKey byte %d was not zeroed after Open returned: %x", i, afterReturn.MegaSession.MasterKey)
				}
			}
		})
	}
}

func TestConnectorOpenRejectsInvalidMegaSession(t *testing.T) {
	const key = "test-encryption-secret-key-32bytes"
	factoryCalled := false
	conn := providerconn.New(key, func(context.Context, string, string, string, string, ...storage.ProviderOption) (storage.StorageProvider, error) {
		factoryCalled = true
		return &stubProvider{}, nil
	})

	_, err := conn.Open(context.Background(), providerconn.Spec{
		Provider:               "mega",
		URL:                    "https://g.api.mega.co.nz",
		Username:               "alice@example.test",
		MegaSessionIDEncrypted: "corrupt-ciphertext",
		MegaMasterKeyEncrypted: "",
	})
	if !errors.Is(err, providerconn.ErrDecodeMegaSession) {
		t.Fatalf("expected ErrDecodeMegaSession, got %v", err)
	}
	if factoryCalled {
		t.Fatal("factory must not be called when MEGA session decoding fails")
	}
}

func TestConnectorOpenIgnoresMegaFieldsForNonMegaProvider(t *testing.T) {
	const key = "test-encryption-secret-key-32bytes"
	conn := providerconn.New(key, func(context.Context, string, string, string, string, ...storage.ProviderOption) (storage.StorageProvider, error) {
		return &stubProvider{}, nil
	})

	_, err := conn.Open(context.Background(), providerconn.Spec{
		Provider:               "webdav",
		URL:                    "https://webdav.example.test",
		Username:               "alice",
		MegaSessionIDEncrypted: "not-decoded-for-webdav",
	})
	if err != nil {
		t.Fatalf("expected non-mega provider to ignore MEGA session fields, got %v", err)
	}
}

type narrowClient interface {
	Close() error
}

type unsupportedClient interface {
	SpecialMethod()
}

func TestOpenWithNarrowInterfaceAndOptions(t *testing.T) {
	const key = "test-encryption-secret-key-32bytes"
	enc, err := crypto.EncryptWithDomain("my-pass", key, crypto.DomainProviderPassword)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	t.Run("custom typed factory receives decrypted password and extra options", func(t *testing.T) {
		var gotPass string
		var gotThreads int
		stub := &stubProvider{}
		conn := providerconn.New(key, nil)

		client, err := providerconn.OpenWith[narrowClient](context.Background(), conn, providerconn.Spec{
			Provider:          "webdav",
			URL:               "https://webdav.example.test",
			Username:          "alice",
			PasswordEncrypted: enc,
			Options:           []storage.ProviderOption{storage.WithProviderThreads(6)},
		}, func(_ context.Context, _, _, _, password string, opts ...storage.ProviderOption) (narrowClient, error) {
			gotPass = password
			var applied storage.ProviderOptions
			for _, opt := range opts {
				opt(&applied)
			}
			gotThreads = applied.Threads
			return stub, nil
		})
		if err != nil {
			t.Fatalf("OpenWith returned error: %v", err)
		}
		if client != stub {
			t.Fatalf("expected stub, got %T", client)
		}
		if gotPass != "my-pass" || gotThreads != 6 {
			t.Fatalf("got (pass=%q, threads=%d), want (%q, 6)", gotPass, gotThreads, "my-pass")
		}
	})

	t.Run("default factory mismatch closes provider and returns ErrUnsupportedProvider", func(t *testing.T) {
		stub := &stubProvider{}
		conn := providerconn.New(key, func(context.Context, string, string, string, string, ...storage.ProviderOption) (storage.StorageProvider, error) {
			return stub, nil
		})

		_, err := providerconn.OpenWith[unsupportedClient](context.Background(), conn, providerconn.Spec{
			Provider:          "webdav",
			URL:               "https://webdav.example.test",
			Username:          "alice",
			PasswordEncrypted: enc,
		}, nil)
		if !errors.Is(err, providerconn.ErrUnsupportedProvider) {
			t.Fatalf("expected ErrUnsupportedProvider, got %v", err)
		}
		if !stub.closed {
			t.Fatal("expected provider to be closed when type assertion fails")
		}
	})

	t.Run("PlaintextPassword, IgnoreDecryptError, and pre-decoded MegaSession", func(t *testing.T) {
		callerKey := []byte{0xaa, 0xbb, 0xcc, 0xdd}
		var capturedOpts []storage.ProviderOption
		var gotPass string
		conn := providerconn.New(key, func(_ context.Context, _, _, _, password string, opts ...storage.ProviderOption) (storage.StorageProvider, error) {
			gotPass = password
			capturedOpts = append([]storage.ProviderOption(nil), opts...)
			return &stubProvider{}, nil
		})

		_, err := conn.Open(context.Background(), providerconn.Spec{
			Provider:          "mega",
			URL:               "https://g.api.mega.co.nz",
			Username:          "alice@example.test",
			PlaintextPassword: "direct-password",
			MegaSession:       storage.MegaSession{ID: "pre-sid", MasterKey: callerKey},
		})
		if err != nil {
			t.Fatalf("Open with plaintext + pre-decoded session failed: %v", err)
		}
		if gotPass != "direct-password" {
			t.Fatalf("got password %q, want %q", gotPass, "direct-password")
		}
		// Caller's slice must remain untouched while the option's copy is zeroed.
		if !bytes.Equal(callerKey, []byte{0xaa, 0xbb, 0xcc, 0xdd}) {
			t.Fatalf("caller MasterKey was mutated: %x", callerKey)
		}
		var after storage.ProviderOptions
		for _, opt := range capturedOpts {
			opt(&after)
		}
		for i, b := range after.MegaSession.MasterKey {
			if b != 0 {
				t.Fatalf("internal MegaSession MasterKey byte %d was not zeroed: %x", i, after.MegaSession.MasterKey)
			}
		}

		// IgnoreDecryptError allows OAuth refresh to recover when stored ciphertext is unreadable.
		_, err = conn.Open(context.Background(), providerconn.Spec{
			Provider:           "dropbox",
			URL:                "https://api.dropboxapi.com",
			Username:           "alice",
			PasswordEncrypted:  "corrupt-ciphertext",
			IgnoreDecryptError: true,
			RefreshOAuth: func(_ context.Context, current string) (string, error) {
				if current != "" {
					t.Fatalf("expected empty password on ignored decrypt error, got %q", current)
				}
				return "recovered-token", nil
			},
		})
		if err != nil {
			t.Fatalf("Open with IgnoreDecryptError failed: %v", err)
		}
		if gotPass != "recovered-token" {
			t.Fatalf("got password %q, want %q", gotPass, "recovered-token")
		}
	})
}

func TestConnector_SessionTokenRefresher(t *testing.T) {
	const key = "test-encryption-secret-key-32bytes"

	cases := []struct {
		name         string
		provider     string
		url          string
		expectOption bool
	}{
		{
			name:         "gmail OAuth forwards mid-session token refresher",
			provider:     "gmail",
			url:          "oauth://gmail",
			expectOption: true,
		},
		{
			name:         "outlook OAuth forwards mid-session token refresher",
			provider:     "outlook",
			url:          "imaps://outlook.office365.com:993",
			expectOption: true,
		},
		{
			name:         "gmail app password skips mid-session token refresher",
			provider:     "gmail",
			url:          "imaps://imap.gmail.com:993",
			expectOption: false,
		},
		{
			name:         "generic imap skips mid-session token refresher",
			provider:     "imap",
			url:          "imaps://imap.example.com:993",
			expectOption: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var capturedOpts []storage.ProviderOption
			conn := providerconn.New(key, func(_ context.Context, _, _, _, _ string, opts ...storage.ProviderOption) (storage.StorageProvider, error) {
				capturedOpts = append([]storage.ProviderOption(nil), opts...)
				return &stubProvider{}, nil
			})

			var calledWithForce bool
			_, err := conn.Open(context.Background(), providerconn.Spec{
				Provider:          tc.provider,
				URL:               tc.url,
				Username:          "user@example.com",
				PlaintextPassword: "initial-token",
				SessionTokenRefresher: func(_ context.Context, force bool) (string, error) {
					calledWithForce = force
					return "refreshed-token", nil
				},
			})
			if err != nil {
				t.Fatalf("Open failed: %v", err)
			}

			var opts storage.ProviderOptions
			for _, opt := range capturedOpts {
				opt(&opts)
			}
			if tc.expectOption {
				if opts.OAuthTokenRefresher == nil {
					t.Fatalf("expected OAuthTokenRefresher option for %s (%s)", tc.provider, tc.url)
				}
				tok, err := opts.OAuthTokenRefresher(context.Background(), true)
				if err != nil {
					t.Fatalf("refresher failed: %v", err)
				}
				if tok != "refreshed-token" || !calledWithForce {
					t.Fatalf("got token=%q force=%v, want refreshed-token / true", tok, calledWithForce)
				}
			} else if opts.OAuthTokenRefresher != nil {
				t.Fatalf("expected no OAuthTokenRefresher option for %s (%s)", tc.provider, tc.url)
			}
		})
	}
}
