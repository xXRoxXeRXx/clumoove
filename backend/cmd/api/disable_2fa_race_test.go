package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"backend/internal/auth"
	"backend/internal/db"
)

// resetDuringDisableStore completes a password reset right before or right after
// 2FA is turned off by another caller.
type resetDuringDisableStore struct {
	db.UserStore
	before, after func()
}

func (s resetDuringDisableStore) DisableUserTOTP(userID string, tokenVersion int64) (int64, error) {
	if s.before != nil {
		s.before()
	}
	version, err := s.UserStore.DisableUserTOTP(userID, tokenVersion)
	if s.after != nil {
		s.after()
	}
	return version, err
}

func TestDisabling2FARacingResetGetsNoAccessToken(t *testing.T) {
	for _, tc := range []struct {
		name       string
		before     bool
		wantStatus int
	}{
		{"reset completes before 2FA is turned off", true, http.StatusUnauthorized},
		{"reset completes before the new access token is issued", false, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := setupChangePassword2FATestDB(t)
			user, backupCode := setupReplacedSecretUser(t, database, 0)
			tokens := db.NewAuthTokenStore(database)
			if err := tokens.CreatePasswordResetToken("reset-hash", user.ID, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			reset := func() {
				if _, err := tokens.ClaimPasswordResetToken(context.Background(), "reset-hash", "owner-hash"); err != nil {
					t.Fatalf("reset password: %v", err)
				}
			}
			api := newTOTPVerificationAPI(database)
			store := resetDuringDisableStore{UserStore: api.users}
			if tc.before {
				store.before = reset
			} else {
				store.after = reset
			}
			api.users = store

			req := httptest.NewRequest(http.MethodPost, "/api/auth/2fa/disable", strings.NewReader(`{"code":"`+backupCode+`"}`))
			claims := &auth.Claims{UserID: user.ID, TokenVersion: user.TokenVersion}
			rec := httptest.NewRecorder()
			api.handle2FADisable(rec, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims)))

			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if _, issued := body["access_token"]; rec.Code != tc.wantStatus || issued {
				t.Errorf("status = %d, access token issued = %v, want %d without a token", rec.Code, issued, tc.wantStatus)
			}
			updated, err := store.GetUserByIDContext(context.Background(), user.ID)
			if err != nil {
				t.Fatal(err)
			}
			if updated.TotpEnabled != tc.before {
				t.Errorf("2FA enabled = %v, want %v", updated.TotpEnabled, tc.before)
			}
		})
	}
}
