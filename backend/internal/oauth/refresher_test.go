package oauth

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
)

const refresherTestKey = "01234567890123456789012345678901"

type recordingSink struct {
	calls    int
	rotated  db.EncryptedOAuthTokens
	expected string
	err      error
}

func (s *recordingSink) Persist(_ context.Context, rotated db.EncryptedOAuthTokens, expected string) error {
	s.calls++
	s.rotated = rotated
	s.expected = expected
	return s.err
}

func newTestRefresher(t *testing.T, locker TokenLocker, now time.Time, refresh func(context.Context, string, string) (*TokenResponse, error)) *Refresher {
	t.Helper()
	sqlDB := sql.OpenDB(&stubRotationDB{})
	t.Cleanup(func() { _ = sqlDB.Close() })
	return NewRefresher(RefresherConfig{
		DB:            sqlDB,
		Cache:         NewRotationCache(),
		LocalLocks:    &KeyLockSet{},
		Locker:        locker,
		EncryptionKey: refresherTestKey,
		Now:           func() time.Time { return now },
		Refresh:       refresh,
	})
}

func providerReturning(access, refresh string, expiresIn int) func(context.Context, string, string) (*TokenResponse, error) {
	return func(context.Context, string, string) (*TokenResponse, error) {
		return &TokenResponse{AccessToken: access, RefreshToken: refresh, ExpiresIn: expiresIn}, nil
	}
}

func TestRefresherSharesInfrastructureAcrossRefreshes(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.November, 14, 12, 0, 0, 0, time.UTC)
	locker := &trackingTokenLocker{}
	hash := db.OAuthTokenRotationHash("u1", "google", "T1")

	var heldDuringRefresh bool
	refresher := newTestRefresher(t, locker, now, func(context.Context, string, string) (*TokenResponse, error) {
		heldDuringRefresh = locker.isHeld("oauth-token", hash, "refresh")
		return &TokenResponse{AccessToken: "at-2", RefreshToken: "T2", ExpiresIn: 3600}, nil
	})

	res, err := refresher.Refresh(context.Background(), OwnerRefresh{
		UserID:       "u1",
		Provider:     "google",
		RefreshToken: "T1",
	})
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if !heldDuringRefresh {
		t.Fatal("Refresh() must run under the distributed lock of the configured locker")
	}
	if res.Token == nil || res.Token.AccessToken != "at-2" {
		t.Fatalf("Refresh() token = %+v, want access at-2", res.Token)
	}
}

func TestRefresherUsesInjectedCredentialSource(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.PostForm.Get("client_id") != "client-id" || r.PostForm.Get("client_secret") != "client-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"via-creds","refresh_token":"T2","expires_in":900}`)
	}))
	defer server.Close()

	creds := newTestCredentialSource(t, server.Client(), map[string]ProviderConfig{
		"google": {TokenURL: server.URL},
	}, "google")
	refresher := NewRefresher(RefresherConfig{
		Credentials:   creds,
		Cache:         NewRotationCache(),
		LocalLocks:    &KeyLockSet{},
		EncryptionKey: refresherTestKey,
	})

	res, err := refresher.Refresh(context.Background(), OwnerRefresh{
		UserID:       "u1",
		Provider:     "google",
		RefreshToken: "T1",
	})
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if res.Token == nil || res.Token.AccessToken != "via-creds" || res.Token.RefreshToken != "T2" {
		t.Fatalf("Refresh() token = %+v, want via-creds / T2", res.Token)
	}
}

func TestRefresherWrapsProviderErrorWithSentinel(t *testing.T) {
	t.Parallel()
	refresher := newTestRefresher(t, nil, time.Now(), func(context.Context, string, string) (*TokenResponse, error) {
		return nil, ErrRefreshTokenInvalid
	})

	_, err := refresher.Refresh(context.Background(), OwnerRefresh{
		UserID:       "u1",
		Provider:     "google",
		RefreshToken: "T1",
	})
	if !errors.Is(err, ErrProviderRefresh) || !errors.Is(err, ErrRefreshTokenInvalid) {
		t.Fatalf("Refresh() error = %v, want ErrProviderRefresh wrapping ErrRefreshTokenInvalid", err)
	}
}

func TestRefresherPersistsEncryptedRotationThroughSink(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.November, 14, 12, 0, 0, 0, time.UTC)
	refresher := newTestRefresher(t, nil, now, providerReturning("plain-access", "plain-refresh", 1800))
	sink := &recordingSink{}

	res, err := refresher.Refresh(context.Background(), OwnerRefresh{
		UserID:          "u1",
		Provider:        "google",
		RefreshToken:    "T1",
		Sink:            sink,
		ExpectedRefresh: "enc-old-refresh",
	})
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if res.Adopted {
		t.Fatal("a successful rotation must not report adoption")
	}
	if sink.calls != 1 || sink.expected != "enc-old-refresh" {
		t.Fatalf("sink calls = %d expected = %q, want one call anchored to enc-old-refresh", sink.calls, sink.expected)
	}
	if wantExpiry := now.Add(1800 * time.Second); !sink.rotated.ExpiresAt.Equal(wantExpiry) {
		t.Fatalf("sink expiry = %v, want %v", sink.rotated.ExpiresAt, wantExpiry)
	}
	if res.Persisted == nil || *res.Persisted != sink.rotated {
		t.Fatalf("res.Persisted = %+v, want what the sink stored %+v", res.Persisted, sink.rotated)
	}

	// The sink only ever sees ciphertext, encrypted under the credential key with
	// the per-token domain, never the provider's plaintext response.
	for _, secret := range []string{"plain-access", "plain-refresh"} {
		if strings.Contains(sink.rotated.Access, secret) || strings.Contains(sink.rotated.Refresh, secret) {
			t.Fatalf("sink received plaintext %q", secret)
		}
	}
	access, err := crypto.DecryptWithDomain(sink.rotated.Access, refresherTestKey, crypto.DomainOAuthAccessToken)
	if err != nil || access != "plain-access" {
		t.Fatalf("stored access decrypts to %q, %v; want plain-access", access, err)
	}
	refresh, err := crypto.DecryptWithDomain(sink.rotated.Refresh, refresherTestKey, crypto.DomainOAuthRefreshToken)
	if err != nil || refresh != "plain-refresh" {
		t.Fatalf("stored refresh decrypts to %q, %v; want plain-refresh", refresh, err)
	}
}

func TestRefresherDefaultsMissingExpiryToOneHour(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.November, 14, 12, 0, 0, 0, time.UTC)
	refresher := newTestRefresher(t, nil, now, providerReturning("a", "r", 0))
	sink := &recordingSink{}

	_, err := refresher.Refresh(context.Background(), OwnerRefresh{
		UserID: "u1", Provider: "google", RefreshToken: "T1",
		Sink:            sink,
		ExpectedRefresh: "enc",
	})
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if want := now.Add(time.Hour); !sink.rotated.ExpiresAt.Equal(want) {
		t.Fatalf("expiry = %v, want %v", sink.rotated.ExpiresAt, want)
	}
}

func TestRefresherAdoptsTheWinnerWhenSuperseded(t *testing.T) {
	t.Parallel()
	refresher := newTestRefresher(t, nil, time.Now(), providerReturning("a", "r", 3600))
	sink := &recordingSink{err: db.ErrOAuthTokenConflict}

	res, err := refresher.Refresh(context.Background(), OwnerRefresh{
		UserID: "u1", Provider: "google", RefreshToken: "T1",
		Sink:            sink,
		ExpectedRefresh: "enc",
		AdoptSuperseded: func(context.Context) (string, bool) { return "winner-access", true },
	})
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if !res.Adopted || res.AdoptedAccess != "winner-access" {
		t.Fatalf("Refresh() = %+v, want the winner adopted", res)
	}
}

func TestRefresherReportsSupersededWhenNothingToAdopt(t *testing.T) {
	t.Parallel()
	refresher := newTestRefresher(t, nil, time.Now(), providerReturning("a", "r", 3600))
	for name, adopt := range map[string]func(context.Context) (string, bool){
		"no adopter":       nil,
		"adopter declines": func(context.Context) (string, bool) { return "", false },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := refresher.Refresh(context.Background(), OwnerRefresh{
				UserID: "u1", Provider: "google", RefreshToken: "T1",
				Sink:            &recordingSink{err: db.ErrOAuthTokenConflict},
				ExpectedRefresh: "enc",
				AdoptSuperseded: adopt,
			})
			if !errors.Is(err, db.ErrOAuthTokenConflict) {
				t.Fatalf("Refresh() error = %v, want a wrapped ErrOAuthTokenConflict", err)
			}
		})
	}
}

func TestRefresherPropagatesSinkFailures(t *testing.T) {
	t.Parallel()
	refresher := newTestRefresher(t, nil, time.Now(), providerReturning("a", "r", 3600))
	boom := errors.New("connection reset")
	adopted := false
	_, err := refresher.Refresh(context.Background(), OwnerRefresh{
		UserID: "u1", Provider: "google", RefreshToken: "T1",
		Sink:            &recordingSink{err: boom},
		ExpectedRefresh: "enc",
		AdoptSuperseded: func(context.Context) (string, bool) { adopted = true; return "x", true },
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Refresh() error = %v, want %v", err, boom)
	}
	if adopted {
		t.Fatal("only a superseded rotation may be adopted, not an arbitrary sink failure")
	}
}

func TestRefresherSkipPersistViaLockedStateLeavesTheSinkUntouched(t *testing.T) {
	t.Parallel()
	refresher := newTestRefresher(t, nil, time.Now(), providerReturning("a", "r", 3600))
	sink := &recordingSink{}

	res, err := refresher.Refresh(context.Background(), OwnerRefresh{
		UserID: "u1", Provider: "google", RefreshToken: "T1",
		Sink:            sink,
		ExpectedRefresh: "enc",
		OnLocked: func(context.Context, string) (LockedState, error) {
			return LockedState{SkipPersist: true}, nil
		},
	})
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if sink.calls != 0 || res.Persisted != nil {
		t.Fatalf("sink calls = %d, Persisted = %+v; want neither when persistence is skipped", sink.calls, res.Persisted)
	}
	if res.Token == nil || res.Token.AccessToken != "a" {
		t.Fatalf("Refresh() token = %+v, want the refreshed access token", res.Token)
	}
}

func TestRefresherWithoutSinkOnlyRecordsRotationHistory(t *testing.T) {
	t.Parallel()
	refresher := newTestRefresher(t, nil, time.Now(), providerReturning("a", "r", 3600))
	res, err := refresher.Refresh(context.Background(), OwnerRefresh{
		UserID: "u1", Provider: "google", RefreshToken: "T1",
	})
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if res.Token == nil || res.Token.RefreshToken != "r" {
		t.Fatalf("Refresh() token = %+v, want the refreshed token", res.Token)
	}
}

type typedNilLocker struct{}

func (*typedNilLocker) TryClaimOAuthLock(context.Context, string, string, string, time.Duration) (string, bool, error) {
	panic("a nil locker must never be claimed")
}
func (*typedNilLocker) ReleaseOAuthLock(context.Context, string, string, string, string) error {
	panic("a nil locker must never be released")
}

// An optional dependency such as an unconfigured *queue.Queue is a nil pointer
// inside a non-nil interface; the refresher must treat it as "no locker".
func TestNewRefresherTreatsTypedNilLockerAsAbsent(t *testing.T) {
	t.Parallel()
	var unconfigured *typedNilLocker
	refresher := newTestRefresher(t, unconfigured, time.Now(), providerReturning("a", "r", 3600))

	res, err := refresher.Refresh(context.Background(), OwnerRefresh{
		UserID: "u1", Provider: "google", RefreshToken: "T1",
	})
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if res.Token == nil {
		t.Fatal("Refresh() returned no token")
	}
}

func TestRefresherNamesThePersistStageAndOwner(t *testing.T) {
	t.Parallel()
	refresher := newTestRefresher(t, nil, time.Now(), providerReturning("a", "r", 3600))

	_, err := refresher.Refresh(context.Background(), OwnerRefresh{
		UserID: "u1", Provider: "google", RefreshToken: "T1", Label: "sync job j1 source",
		Sink:            &recordingSink{err: errors.New("connection reset")},
		ExpectedRefresh: "enc",
	})
	if !errors.Is(err, ErrRotatedTokenPersist) || errors.Is(err, ErrRotatedTokenEncrypt) {
		t.Fatalf("Refresh() error = %v, want the persist stage only", err)
	}
	if !strings.Contains(err.Error(), "sync job j1 source") {
		t.Fatalf("Refresh() error = %q, want it to name the owner", err)
	}
}

func TestAdoptDecryptedWinner(t *testing.T) {
	t.Parallel()
	refresher := newTestRefresher(t, nil, time.Now(), nil)
	winner, err := crypto.EncryptWithDomain("winner-access", refresherTestKey, crypto.DomainOAuthAccessToken)
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		load       func(context.Context) (string, error)
		wantAccess string
		wantOK     bool
	}{
		"decrypts the winner":    {load: func(context.Context) (string, error) { return winner, nil }, wantAccess: "winner-access", wantOK: true},
		"load failure declines":  {load: func(context.Context) (string, error) { return "", errors.New("gone") }},
		"undecryptable declines": {load: func(context.Context) (string, error) { return "not-ciphertext", nil }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			access, ok := refresher.AdoptDecryptedWinner(tc.load)(context.Background())
			if access != tc.wantAccess || ok != tc.wantOK {
				t.Fatalf("adopt = %q, %v; want %q, %v", access, ok, tc.wantAccess, tc.wantOK)
			}
		})
	}
}

func TestRefresherAdoptsDecryptedWinnerThroughTheHook(t *testing.T) {
	t.Parallel()
	refresher := newTestRefresher(t, nil, time.Now(), providerReturning("a", "r", 3600))
	winner, _ := crypto.EncryptWithDomain("winner-access", refresherTestKey, crypto.DomainOAuthAccessToken)

	res, err := refresher.Refresh(context.Background(), OwnerRefresh{
		UserID: "u1", Provider: "google", RefreshToken: "T1",
		Sink:            &recordingSink{err: db.ErrOAuthTokenConflict},
		ExpectedRefresh: "enc",
		AdoptSuperseded: refresher.AdoptDecryptedWinner(func(context.Context) (string, error) { return winner, nil }),
	})
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if !res.Adopted || res.AdoptedAccess != "winner-access" {
		t.Fatalf("Refresh() = %+v, want the decrypted winner adopted", res)
	}
}

// Call sites no longer wrap the provider call in their own timeout, so the
// refresher must hand the callback a context that is already bounded.
func TestRefresherBoundsTheProviderCall(t *testing.T) {
	t.Parallel()
	var deadline time.Time
	var hasDeadline bool
	refresher := newTestRefresher(t, nil, time.Now(), func(ctx context.Context, _, _ string) (*TokenResponse, error) {
		deadline, hasDeadline = ctx.Deadline()
		return &TokenResponse{AccessToken: "a", RefreshToken: "r", ExpiresIn: 3600}, nil
	})

	_, err := refresher.Refresh(context.Background(), OwnerRefresh{
		UserID: "u1", Provider: "google", RefreshToken: "T1",
	})
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if !hasDeadline || time.Until(deadline) > tokenRefreshTimeout {
		t.Fatalf("provider call deadline = %v (set=%v), want within %v", deadline, hasDeadline, tokenRefreshTimeout)
	}
}
