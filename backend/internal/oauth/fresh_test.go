package oauth

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
)

var freshTestNow = time.Date(2026, time.November, 14, 12, 0, 0, 0, time.UTC)

// fakeOwner is one stored credential. stored is what the database holds, which
// may differ from what the caller read earlier.
type fakeOwner struct {
	stored  StoredToken
	loadErr error
	loads   int
	sinks   int
	// winner is stored by someone else at the moment the owner persists.
	winner   *StoredToken
	persists int
	// closed owners reject every token, like a finished restore run.
	closed bool
}

func (o *fakeOwner) Persist(_ context.Context, rotated db.EncryptedOAuthTokens, expected string) error {
	if o.winner != nil {
		o.stored, o.winner = *o.winner, nil
	}
	if o.closed || expected == "" || o.stored.Refresh.String != expected {
		return db.ErrOAuthTokenConflict
	}
	o.persists++
	o.stored = StoredToken{Access: rotated.Access, Refresh: rotated.NullRefresh(), ExpiresAt: rotated.NullExpiresAt()}
	return nil
}

func (o *fakeOwner) owner(current StoredToken) TokenOwner {
	return TokenOwner{
		UserID: "u1", Provider: "google", Label: "owner 1", Current: current,
		Load: func(context.Context) (StoredToken, error) {
			o.loads++
			return o.stored, o.loadErr
		},
		Sink: func() db.OAuthTokenSink { o.sinks++; return o },
	}
}

func storedToken(t *testing.T, access, refresh string, lifetime time.Duration) StoredToken {
	t.Helper()
	accessEnc, err := crypto.EncryptWithDomain(access, refresherTestKey, crypto.DomainOAuthAccessToken)
	if err != nil {
		t.Fatal(err)
	}
	refreshEnc, err := crypto.EncryptWithDomain(refresh, refresherTestKey, crypto.DomainOAuthRefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	return StoredToken{
		Access:    accessEnc,
		Refresh:   sql.NullString{String: refreshEnc, Valid: true},
		ExpiresAt: sql.NullTime{Time: freshTestNow.Add(lifetime), Valid: true},
	}
}

func openAccess(t *testing.T, token StoredToken) string {
	t.Helper()
	access, err := crypto.DecryptWithDomain(token.Access, refresherTestKey, crypto.DomainOAuthAccessToken)
	if err != nil {
		t.Fatal(err)
	}
	return access
}

// busyOnceLocker lets another worker hold the token lock for one attempt.
type busyOnceLocker struct {
	trackingTokenLocker
	asked bool
}

func (l *busyOnceLocker) TryClaimOAuthLock(ctx context.Context, jobType, jobID, role string, ttl time.Duration) (string, bool, error) {
	if !l.asked {
		l.asked = true
		return "", false, nil
	}
	return l.trackingTokenLocker.TryClaimOAuthLock(ctx, jobType, jobID, role, ttl)
}

func TestEnsureFresh(t *testing.T) {
	t.Parallel()
	loadErr := errors.New("db down")
	for name, tc := range map[string]struct {
		// current is what the caller read; stored defaults to it.
		current func(*testing.T) StoredToken
		stored  func(*testing.T) StoredToken
		winner  func(*testing.T) StoredToken
		loadErr error
		busy    bool
		closed  bool
		opts    FreshOptions

		wantRefreshed string // refresh token sent to the provider
		wantOutcome   FreshOutcome
		wantAccess    string
		wantPersists  int
		wantErr       error
	}{
		"a token beyond the margin is left alone": {
			current:     func(t *testing.T) StoredToken { return storedToken(t, "a", "r", 3*time.Minute) },
			wantOutcome: TokenUnchanged,
		},
		"a token within the default margin is refreshed": {
			current:       func(t *testing.T) StoredToken { return storedToken(t, "a", "r", 119*time.Second) },
			wantRefreshed: "r", wantOutcome: TokenRotated, wantAccess: "new-access", wantPersists: 1,
		},
		"the margin can be widened": {
			current:       func(t *testing.T) StoredToken { return storedToken(t, "a", "r", 3*time.Minute) },
			opts:          FreshOptions{Margin: 5 * time.Minute},
			wantRefreshed: "r", wantOutcome: TokenRotated, wantAccess: "new-access", wantPersists: 1,
		},
		"a missing expiry is refreshed": {
			current: func(t *testing.T) StoredToken {
				token := storedToken(t, "a", "r", time.Hour)
				token.ExpiresAt = sql.NullTime{}
				return token
			},
			wantRefreshed: "r", wantOutcome: TokenRotated, wantAccess: "new-access", wantPersists: 1,
		},
		"a missing access token is refreshed": {
			current: func(t *testing.T) StoredToken {
				token := storedToken(t, "a", "r", time.Hour)
				token.Access = ""
				return token
			},
			wantRefreshed: "r", wantOutcome: TokenRotated, wantAccess: "new-access", wantPersists: 1,
		},
		"a failed reload stops before the provider is asked": {
			current: func(t *testing.T) StoredToken { return storedToken(t, "a", "r", -time.Minute) },
			loadErr: loadErr,
			wantErr: ErrOwnerReload,
		},
		"a due refresh without a refresh token fails": {
			current: func(t *testing.T) StoredToken {
				token := storedToken(t, "a", "r", -time.Minute)
				token.Refresh = sql.NullString{}
				return token
			},
			wantErr: ErrNoRefreshToken,
		},
		"a refresh token removed meanwhile is not used": {
			current: func(t *testing.T) StoredToken { return storedToken(t, "a", "r", -time.Minute) },
			stored:  func(*testing.T) StoredToken { return StoredToken{} },
			wantErr: ErrNoRefreshToken,
		},
		"an unreadable refresh token fails": {
			current: func(t *testing.T) StoredToken {
				token := storedToken(t, "a", "r", -time.Minute)
				token.Refresh.String = "unreadable"
				return token
			},
			wantErr: ErrStoredTokenDecrypt,
		},
		"a token renewed before the lock is adopted": {
			current:     func(t *testing.T) StoredToken { return storedToken(t, "a", "r", -time.Minute) },
			stored:      func(t *testing.T) StoredToken { return storedToken(t, "winner", "r2", time.Hour) },
			wantOutcome: TokenAdopted, wantAccess: "winner",
		},
		"a token renewed while waiting for the lock is adopted": {
			current:     func(t *testing.T) StoredToken { return storedToken(t, "a", "r", -time.Minute) },
			stored:      func(t *testing.T) StoredToken { return storedToken(t, "winner", "r2", time.Hour) },
			busy:        true,
			wantOutcome: TokenAdopted, wantAccess: "winner",
		},
		"a changed refresh token replaces the outdated one": {
			current:       func(t *testing.T) StoredToken { return storedToken(t, "a", "r", -time.Minute) },
			stored:        func(t *testing.T) StoredToken { return storedToken(t, "b", "r2", -time.Second) },
			wantRefreshed: "r2", wantOutcome: TokenRotated, wantAccess: "new-access", wantPersists: 1,
		},
		"a token replaced during the refresh wins": {
			current:       func(t *testing.T) StoredToken { return storedToken(t, "a", "r", -time.Minute) },
			winner:        func(t *testing.T) StoredToken { return storedToken(t, "winner", "r2", time.Hour) },
			wantRefreshed: "r", wantOutcome: TokenAdopted, wantAccess: "winner",
		},
		"credentials removed during the refresh are not revived": {
			current:       func(t *testing.T) StoredToken { return storedToken(t, "a", "r", -time.Minute) },
			winner:        func(*testing.T) StoredToken { return StoredToken{} },
			wantRefreshed: "r", wantErr: db.ErrOAuthTokenConflict,
		},
		"an owner that no longer accepts tokens keeps its outdated one": {
			current:       func(t *testing.T) StoredToken { return storedToken(t, "a", "r", -time.Minute) },
			closed:        true,
			wantRefreshed: "r", wantErr: db.ErrOAuthTokenConflict,
		},
		"a forced refresh does not return the rejected token of a closed owner": {
			current:       func(t *testing.T) StoredToken { return storedToken(t, "rejected", "r", time.Hour) },
			closed:        true,
			opts:          FreshOptions{Force: true},
			wantRefreshed: "r", wantErr: db.ErrOAuthTokenConflict,
		},
		"an expired token stored during the refresh is not adopted": {
			current:       func(t *testing.T) StoredToken { return storedToken(t, "a", "r", -time.Minute) },
			winner:        func(t *testing.T) StoredToken { return storedToken(t, "b", "r2", -time.Second) },
			wantRefreshed: "r", wantErr: db.ErrOAuthTokenConflict,
		},
		"force refreshes a token that has not expired": {
			current:       func(t *testing.T) StoredToken { return storedToken(t, "a", "r", time.Hour) },
			opts:          FreshOptions{Force: true},
			wantRefreshed: "r", wantOutcome: TokenRotated, wantAccess: "new-access", wantPersists: 1,
		},
		"force adopts a token stored since": {
			current:     func(t *testing.T) StoredToken { return storedToken(t, "rejected", "r", time.Hour) },
			stored:      func(t *testing.T) StoredToken { return storedToken(t, "winner", "r2", time.Hour) },
			opts:        FreshOptions{Force: true},
			wantOutcome: TokenAdopted, wantAccess: "winner",
		},
		"a supplied foreign token never changes the owner": {
			current:       func(t *testing.T) StoredToken { return storedToken(t, "a", "r", time.Hour) },
			opts:          FreshOptions{SuppliedRefresh: "foreign"},
			wantRefreshed: "foreign", wantOutcome: TokenRotated, wantAccess: "new-access",
		},
		"a supplied token that is the stored one is persisted": {
			current:       func(t *testing.T) StoredToken { return storedToken(t, "a", "r", time.Hour) },
			opts:          FreshOptions{SuppliedRefresh: "r"},
			wantRefreshed: "r", wantOutcome: TokenRotated, wantAccess: "new-access", wantPersists: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			current := tc.current(t)
			owner := &fakeOwner{stored: current, loadErr: tc.loadErr, closed: tc.closed}
			if tc.stored != nil {
				owner.stored = tc.stored(t)
			}
			before := owner.stored
			if tc.winner != nil {
				winner := tc.winner(t)
				owner.winner = &winner
			}
			var locker TokenLocker = &trackingTokenLocker{}
			if tc.busy {
				locker = &busyOnceLocker{}
			}
			refreshed := ""
			refresher := newTestRefresher(t, locker, freshTestNow, func(_ context.Context, _, refresh string) (*TokenResponse, error) {
				refreshed += refresh
				return &TokenResponse{AccessToken: "new-access", RefreshToken: "new-refresh", ExpiresIn: 900}, nil
			})

			got, err := refresher.EnsureFresh(context.Background(), owner.owner(current), tc.opts)

			if refreshed != tc.wantRefreshed {
				t.Fatalf("provider was asked to refresh %q, want %q", refreshed, tc.wantRefreshed)
			}
			if owner.persists != tc.wantPersists {
				t.Fatalf("persisted %d times, want %d", owner.persists, tc.wantPersists)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || (tc.loadErr != nil && !errors.Is(err, tc.loadErr)) {
					t.Fatalf("error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("EnsureFresh() error = %v", err)
			}
			if got.Outcome != tc.wantOutcome || got.AccessToken != tc.wantAccess {
				t.Fatalf("got outcome %d with %q, want %d with %q", got.Outcome, got.AccessToken, tc.wantOutcome, tc.wantAccess)
			}
			if got.Stored != owner.stored {
				t.Fatalf("Stored = %+v, want what the owner holds: %+v", got.Stored, owner.stored)
			}
			switch {
			case tc.wantPersists > 0 || tc.wantOutcome == TokenAdopted:
				if stored := openAccess(t, got.Stored); stored != tc.wantAccess {
					t.Fatalf("stored access = %q, want %q", stored, tc.wantAccess)
				}
			case owner.stored != before:
				t.Fatalf("the stored credentials changed to %+v", owner.stored)
			}
			if tc.wantOutcome == TokenRotated && (got.RefreshToken != "new-refresh" || !got.ExpiresAt.Time.Equal(freshTestNow.Add(15*time.Minute))) {
				t.Fatalf("rotated pair = %q until %v", got.RefreshToken, got.ExpiresAt)
			}
		})
	}
}

func TestEnsureFreshTouchesNothingWithoutADueRefresh(t *testing.T) {
	t.Parallel()
	refresher := newTestRefresher(t, nil, freshTestNow, providerReturning("a", "r", 60))
	for name, provider := range map[string]string{"fresh token": "google", "provider without OAuth": "webdav"} {
		owner := &fakeOwner{}
		current := storedToken(t, "a", "r", time.Hour)
		if provider == "webdav" {
			current = StoredToken{Access: "password"}
		}
		target := owner.owner(current)
		target.Provider = provider
		got, err := refresher.EnsureFresh(context.Background(), target, FreshOptions{})
		if err != nil || got.Outcome != TokenUnchanged || got.Stored != current {
			t.Errorf("%s: EnsureFresh() = %+v, %v", name, got, err)
		}
		if owner.loads != 0 || owner.sinks != 0 {
			t.Errorf("%s: %d loads, %d sinks, want none", name, owner.loads, owner.sinks)
		}
	}
}

func TestEnsureFreshReportsAProviderRejection(t *testing.T) {
	t.Parallel()
	refresher := newTestRefresher(t, nil, freshTestNow, func(context.Context, string, string) (*TokenResponse, error) {
		return nil, ErrRefreshTokenInvalid
	})
	current := storedToken(t, "a", "r", -time.Minute)
	_, err := refresher.EnsureFresh(context.Background(), (&fakeOwner{stored: current}).owner(current), FreshOptions{})
	if !errors.Is(err, ErrProviderRefresh) || !errors.Is(err, ErrRefreshTokenInvalid) {
		t.Fatalf("error = %v, want the provider's rejection", err)
	}
}

// jobStores serves both job adapters and records which sink was requested.
type jobStores struct {
	migration *db.Migration
	syncJob   *db.SyncJob
	sinkFor   [2]string
	sink      reauthRecorder
}

type reauthRecorder struct{ recordingSink }

func (*reauthRecorder) Reauthorize(context.Context, db.EncryptedOAuthTokens) error { return nil }

func (s *jobStores) GetMigrationContext(context.Context, string) (*db.Migration, error) {
	return s.migration, nil
}
func (s *jobStores) TokenSink(id, role string) db.OAuthReauthSink {
	s.sinkFor = [2]string{id, role}
	return &s.sink
}
func (s *jobStores) GetSyncJobContext(context.Context, string) (*db.SyncJob, error) {
	return s.syncJob, nil
}
func (s *jobStores) SyncJobTokenSink(id, role string) db.OAuthReauthSink {
	return s.TokenSink(id, role)
}

// The job adapters must refresh exactly the requested side and leave the job
// with what is stored now.
func TestJobTokensRefreshOneSide(t *testing.T) {
	t.Parallel()
	source, target := storedToken(t, "source", "source-refresh", -time.Minute), storedToken(t, "target", "target-refresh", -time.Minute)
	for _, role := range []string{"source", "target"} {
		untouched := map[string]StoredToken{"source": target, "target": source}[role]
		other := map[string]string{"source": "target", "target": "source"}[role]

		newMigration := func() *db.Migration {
			mig := &db.Migration{ID: "job-1", SourceProvider: "google", TargetProvider: "google"}
			setMigrationToken(mig, "source", source)
			setMigrationToken(mig, "target", target)
			return mig
		}
		newSync := func() *db.SyncJob {
			job := &db.SyncJob{ID: "job-1", SourceProvider: "google", TargetProvider: "google"}
			setSyncJobToken(job, "source", source)
			setSyncJobToken(job, "target", target)
			return job
		}
		mig, job := newMigration(), newSync()
		for kind, tc := range map[string]struct {
			ensure func(*Refresher) (string, error)
			token  func(role string) StoredToken
		}{
			"migration": {
				ensure: func(r *Refresher) (string, error) {
					return r.EnsureFreshMigrationToken(context.Background(), mig, role, "old")
				},
				token: func(role string) StoredToken { return MigrationToken(mig, role) },
			},
			"sync": {
				ensure: func(r *Refresher) (string, error) {
					return r.EnsureFreshSyncToken(context.Background(), job, role, "old")
				},
				token: func(role string) StoredToken { return SyncJobToken(job, role) },
			},
		} {
			t.Run(kind+"/"+role, func(t *testing.T) {
				stores := &jobStores{migration: newMigration(), syncJob: newSync()}
				var refreshed string
				refresher := NewRefresher(RefresherConfig{
					Migrations: stores, Syncs: stores,
					LocalLocks: &KeyLockSet{}, EncryptionKey: refresherTestKey,
					Now: func() time.Time { return freshTestNow },
					Refresh: func(_ context.Context, _, refresh string) (*TokenResponse, error) {
						refreshed = refresh
						return &TokenResponse{AccessToken: "new-access", RefreshToken: "new-refresh", ExpiresIn: 900}, nil
					},
				})
				access, err := tc.ensure(refresher)
				if err != nil || access != "new-access" {
					t.Fatalf("access = %q, %v", access, err)
				}
				if refreshed != role+"-refresh" || stores.sinkFor != [2]string{"job-1", role} {
					t.Fatalf("refreshed %q into %v", refreshed, stores.sinkFor)
				}
				if got := tc.token(role); openAccess(t, got) != "new-access" || got.Refresh.String != stores.sink.rotated.Refresh {
					t.Fatalf("%s side = %+v, want the persisted pair", role, got)
				}
				if got := tc.token(other); got != untouched {
					t.Fatalf("%s side changed to %+v", other, got)
				}
			})
		}
	}
}

func TestJobTokenWithoutRefreshToken(t *testing.T) {
	t.Parallel()
	refresher := newTestRefresher(t, nil, freshTestNow, nil)
	mig := &db.Migration{ID: "m1", SourceProvider: "google"}
	if got, err := refresher.EnsureFreshMigrationToken(context.Background(), mig, "source", "tok"); err != nil || got != "tok" {
		t.Fatalf("EnsureFreshMigrationToken() = %q, %v; want the caller's token", got, err)
	}
	if _, err := refresher.ForceRefreshMigrationToken(context.Background(), mig, "source"); !errors.Is(err, ErrNoRefreshToken) {
		t.Fatalf("ForceRefreshMigrationToken() error = %v, want ErrNoRefreshToken", err)
	}
}
