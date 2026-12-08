package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"backend/internal/auth"
	"backend/internal/db"
)

// fakeProfileStore is an in-memory db.ProfileStore for handler tests. owners
// maps profile id to owning user id.
type fakeProfileStore struct {
	profiles  map[string]db.ConnectionProfile
	owners    map[string]string
	createErr error
	listErr   error
	deleted   []string
	created   []*db.ConnectionProfile
	updated   map[string]db.UpdateConnectionProfileInput
}

func newFakeProfileStore() *fakeProfileStore {
	return &fakeProfileStore{
		profiles: map[string]db.ConnectionProfile{},
		owners:   map[string]string{},
		updated:  map[string]db.UpdateConnectionProfileInput{},
	}
}

func (f *fakeProfileStore) add(p db.ConnectionProfile) {
	f.profiles[p.ID] = p
	f.owners[p.ID] = p.UserID
}

func (f *fakeProfileStore) CreateConnectionProfile(_ context.Context, p *db.ConnectionProfile) (string, error) {
	if f.createErr != nil {
		return "", f.createErr
	}
	p.ID = "created-1"
	f.created = append(f.created, p)
	return p.ID, nil
}

func (f *fakeProfileStore) GetConnectionProfile(_ context.Context, id string) (*db.ConnectionProfile, error) {
	p, ok := f.profiles[id]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return &p, nil
}

func (f *fakeProfileStore) ListConnectionProfiles(_ context.Context, userID string) ([]db.ConnectionProfile, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []db.ConnectionProfile
	for _, p := range f.profiles {
		if p.UserID == userID {
			out = append(out, p)
		}
	}
	return out, nil
}

func (f *fakeProfileStore) UpdateConnectionProfile(_ context.Context, id string, in db.UpdateConnectionProfileInput) error {
	f.updated[id] = in
	return nil
}

func (f *fakeProfileStore) UpdateConnectionProfileMegaSession(context.Context, string, string, string, string) error {
	return nil
}

func (f *fakeProfileStore) DeleteConnectionProfile(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeProfileStore) VerifyProfileOwnership(_ context.Context, profileID, userID string) (bool, error) {
	return f.owners[profileID] == userID && userID != "", nil
}

func (f *fakeProfileStore) TokenSink(string) db.OAuthTokenSink { return nil }

func newFakeStoreProfileAPI(store db.ProfileStore) *profileAPI {
	return newProfileAPI(profileDependencies{
		store:         store,
		encryptionKey: "01234567890123456789012345678901",
		rateLimiter:   allowAllFileRateLimiter{},
		requestEnv: requestEnv{
			requireUserID: requireAuthenticatedUserID,
			clientIP:      func(*http.Request) string { return "203.0.113.1" },
			logf:          func(*http.Request, string, ...any) {},
		},
	})
}

func TestProfileHandlersUseTheProfileStore(t *testing.T) {
	store := newFakeProfileStore()
	store.add(db.ConnectionProfile{ID: "mine", UserID: "user-1", Name: "Mine", Provider: "nextcloud", URL: "https://a.example.test"})
	store.add(db.ConnectionProfile{ID: "theirs", UserID: "user-2", Name: "Theirs", Provider: "nextcloud", URL: "https://b.example.test"})
	api := newFakeStoreProfileAPI(store)

	t.Run("list returns only the caller's profiles", func(t *testing.T) {
		rec := serveProfile(t, api, http.MethodGet, "/api/profiles", "user-1")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "Mine") || strings.Contains(rec.Body.String(), "Theirs") {
			t.Fatalf("unexpected body: %s", rec.Body.String())
		}
	})

	t.Run("list failure is a typed 500", func(t *testing.T) {
		store.listErr = errors.New("boom")
		defer func() { store.listErr = nil }()
		rec := serveProfile(t, api, http.MethodGet, "/api/profiles", "user-1")
		assertAPIError(t, rec, http.StatusInternalServerError, ErrInternalError)
	})

	t.Run("get of a foreign profile is a 404", func(t *testing.T) {
		rec := serveProfile(t, api, http.MethodGet, "/api/profiles/theirs", "user-1")
		assertAPIError(t, rec, http.StatusNotFound, ErrProfileNotFound)
	})

	t.Run("delete of a foreign profile never reaches the store", func(t *testing.T) {
		rec := serveProfile(t, api, http.MethodDelete, "/api/profiles/theirs", "user-1")
		assertAPIError(t, rec, http.StatusNotFound, ErrProfileNotFound)
		if len(store.deleted) != 0 {
			t.Fatalf("deleted = %v, want none", store.deleted)
		}
	})

	t.Run("delete of an owned profile", func(t *testing.T) {
		rec := serveProfile(t, api, http.MethodDelete, "/api/profiles/mine", "user-1")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if len(store.deleted) != 1 || store.deleted[0] != "mine" {
			t.Fatalf("deleted = %v, want [mine]", store.deleted)
		}
	})
}

func TestCreateProfileMapsStoreErrors(t *testing.T) {
	store := newFakeProfileStore()
	api := newFakeStoreProfileAPI(store)
	body := `{"name":"n","provider":"nextcloud","url":"https://nc.example.test","username":"u","password":"p"}`

	post := func() *httptest.ResponseRecorder {
		return servePostAsUser(t, api.registerRoutesWithHandler, "/api/profiles", "user-1", body)
	}

	rec := post()
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if len(store.created) != 1 || store.created[0].UserID != "user-1" {
		t.Fatalf("created = %+v", store.created)
	}

	store.createErr = errors.New("insert exploded")
	rec = post()
	assertAPIError(t, rec, http.StatusInternalServerError, ErrInternalError)
}

func TestProfileHandlersPersistAndExposeOAuthScopes(t *testing.T) {
	store := newFakeProfileStore()
	api := newFakeStoreProfileAPI(store)

	t.Run("create stores normalized oauth_scopes", func(t *testing.T) {
		body := `{"name":"Work OneDrive","provider":"onedrive","url":"oauth://onedrive","username":"ada@contoso.test","password":"tok","refresh_token":"ref","oauth_user":"ada@contoso.test","oauth_scopes":["User.Read","Files.ReadWrite.All","Calendars.Read","Contacts.Read"]}`
		rec := servePostAsUser(t, api.registerRoutesWithHandler, "/api/profiles", "user-1", body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if len(store.created) != 1 {
			t.Fatalf("created = %d, want 1", len(store.created))
		}
		got := strings.Join(store.created[0].OAuthScopes, " ")
		want := "User.Read Files.ReadWrite.All Calendars.Read Contacts.Read"
		if got != want {
			t.Fatalf("created OAuthScopes = %q, want %q", got, want)
		}
	})

	t.Run("get and list expose oauth_scopes", func(t *testing.T) {
		store.add(db.ConnectionProfile{
			ID:          "od-1",
			UserID:      "user-1",
			Name:        "OneDrive Outlook",
			Provider:    "onedrive",
			URL:         "oauth://onedrive",
			OAuthUser:   "ada@contoso.test",
			OAuthScopes: []string{"User.Read", "Files.ReadWrite.All", "Calendars.Read", "Contacts.Read"},
		})
		rec := serveProfile(t, api, http.MethodGet, "/api/profiles/od-1", "user-1")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"oauth_scopes":["User.Read","Files.ReadWrite.All","Calendars.Read","Contacts.Read"]`) {
			t.Fatalf("GET /api/profiles/od-1 missing oauth_scopes: %s", rec.Body.String())
		}
	})

	t.Run("update sets oauth_scopes when provided and leaves nil when omitted", func(t *testing.T) {
		store.add(db.ConnectionProfile{
			ID:          "od-2",
			UserID:      "user-1",
			Name:        "OneDrive Files",
			Provider:    "onedrive",
			URL:         "oauth://onedrive",
			OAuthUser:   "ada@contoso.test",
			OAuthScopes: []string{"User.Read", "Files.ReadWrite.All"},
		})

		mux := http.NewServeMux()
		api.registerRoutesWithHandler(mux, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"})))
			})
		}, nil)

		// Rename only: oauth_scopes omitted -> Input.OAuthScopes must be nil.
		renameReq := httptest.NewRequest(http.MethodPut, "/api/profiles/od-2", strings.NewReader(`{"name":"OneDrive Renamed"}`))
		renameReq.Header.Set("Content-Type", "application/json")
		renameRec := httptest.NewRecorder()
		mux.ServeHTTP(renameRec, renameReq)
		if renameRec.Code != http.StatusOK {
			t.Fatalf("rename status = %d: %s", renameRec.Code, renameRec.Body.String())
		}
		if store.updated["od-2"].OAuthScopes != nil {
			t.Fatalf("rename unexpectedly modified OAuthScopes: %v", *store.updated["od-2"].OAuthScopes)
		}

		// Reauthorize with Outlook scopes: Input.OAuthScopes must be populated.
		reauthReq := httptest.NewRequest(http.MethodPut, "/api/profiles/od-2", strings.NewReader(`{"password":"new-tok","refresh_token":"new-ref","oauth_user":"ada@contoso.test","oauth_scopes":["User.Read","Files.ReadWrite.All","Calendars.Read","Contacts.Read"]}`))
		reauthReq.Header.Set("Content-Type", "application/json")
		reauthRec := httptest.NewRecorder()
		mux.ServeHTTP(reauthRec, reauthReq)
		if reauthRec.Code != http.StatusOK {
			t.Fatalf("reauth status = %d: %s", reauthRec.Code, reauthRec.Body.String())
		}
		if store.updated["od-2"].OAuthScopes == nil {
			t.Fatal("reauth did not set OAuthScopes")
		}
		if got := strings.Join(*store.updated["od-2"].OAuthScopes, " "); got != "User.Read Files.ReadWrite.All Calendars.Read Contacts.Read" {
			t.Fatalf("updated OAuthScopes = %q", got)
		}
	})
}

func servePostAsUser(t *testing.T, register authenticatedRegistrar, path, userID, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	register(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, &auth.Claims{UserID: userID})))
		})
	}, nil)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}
