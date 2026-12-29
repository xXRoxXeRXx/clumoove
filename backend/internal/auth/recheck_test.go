package auth

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"backend/internal/db"
)

func TestRecheckSession(t *testing.T) {
	const secret = "secret-key-32-bytes-long-abcdefghij!!"
	lookupErr := errors.New("database unavailable")
	tests := []struct {
		name    string
		change  func(*db.UserAuthState)
		err     error
		wait    time.Duration
		wantErr error
	}{
		{name: "unchanged"},
		{name: "within expiry leeway", wait: accessTokenTTL + tokenLeeway - time.Second},
		{name: "expired", wait: accessTokenTTL + tokenLeeway + time.Second, wantErr: ErrSessionEnded},
		{name: "suspended", change: func(s *db.UserAuthState) { s.Active = false }, wantErr: ErrSessionEnded},
		{name: "credentials changed", change: func(s *db.UserAuthState) { s.TokenVersion++ }, wantErr: ErrSessionEnded},
		{name: "must change password", change: func(s *db.UserAuthState) { s.MustChangePassword = true }, wantErr: ErrSessionEnded},
		{name: "user deleted", err: sql.ErrNoRows, wantErr: ErrSessionEnded},
		{name: "lookup fails", err: lookupErr, wantErr: lookupErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				user := testUser()
				state := db.UserAuthState{Active: true, Role: user.Role, TokenVersion: user.TokenVersion}
				var stateErr error
				lookup := func(string) (*db.UserAuthState, error) {
					current := state
					return &current, stateErr
				}
				token, err := GenerateAccessToken(user, secret)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodGet, "/stream", nil)
				req.Header.Set("Authorization", "Bearer "+token)
				called := false
				AuthMiddlewareWithAuthStateLookup(secret, lookup)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					called = true
					if err := RecheckSession(r.Context()); err != nil {
						t.Fatalf("recheck right after authentication: %v", err)
					}
					time.Sleep(tt.wait)
					if tt.change != nil {
						tt.change(&state)
					}
					stateErr = tt.err
					if err := RecheckSession(r.Context()); !errors.Is(err, tt.wantErr) {
						t.Fatalf("RecheckSession() = %v, want %v", err, tt.wantErr)
					}
				})).ServeHTTP(httptest.NewRecorder(), req)
				if !called {
					t.Fatal("request was rejected by the middleware")
				}
			})
		})
	}
	if err := RecheckSession(context.Background()); err != nil {
		t.Fatalf("RecheckSession() without session = %v", err)
	}
}
