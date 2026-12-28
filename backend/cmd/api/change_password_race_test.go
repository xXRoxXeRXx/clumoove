package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"backend/internal/auth"
	"backend/internal/db"
)

// resetDuringChangeStore completes the owner's password reset right before or
// right after the password change of another caller is saved.
type resetDuringChangeStore struct {
	db.UserStore
	before, after func()
}

func (s resetDuringChangeStore) UpdateUserPassword(id, newHash string, tokenVersion int64) (int64, error) {
	if s.before != nil {
		s.before()
	}
	version, err := s.UserStore.UpdateUserPassword(id, newHash, tokenVersion)
	if s.after != nil {
		s.after()
	}
	return version, err
}

func TestPasswordChangeRacingResetLosesToReset(t *testing.T) {
	for _, tc := range []struct {
		name               string
		mustChange, before bool
	}{
		{"reset completes before the change is saved", false, true},
		{"reset completes before a forced change is saved", true, true},
		{"reset completes before the new session starts", false, false},
		{"reset completes before the session of a forced change starts", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := setupChangePassword2FATestDB(t)
			user := createChangePasswordTestUser(t, database, false)
			tokens := db.NewAuthTokenStore(database)
			if err := tokens.CreatePasswordResetToken("reset-hash", user.ID, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			reset := func() {
				if _, err := tokens.ClaimPasswordResetToken(context.Background(), "reset-hash", "owner-hash"); err != nil {
					t.Fatalf("reset password: %v", err)
				}
			}
			store := resetDuringChangeStore{UserStore: db.NewUserStore(database)}
			if tc.before {
				store.before = reset
			} else {
				store.after = reset
			}
			s := &APIServer{db: database, jwtSecret: "test-jwt-secret-at-least-32-bytes-long!!", rateLimiter: allowRateLimiter{}}
			api := s.accounts()
			api.users = store

			body := `{"current_password":"initial-password-123","new_password":"BrandNewPassword-456","confirm_password":"BrandNewPassword-456"}`
			req := httptest.NewRequest(http.MethodPost, "/api/auth/change-password", strings.NewReader(body))
			claims := &auth.Claims{UserID: user.ID, MustChangePassword: tc.mustChange}
			rec := httptest.NewRecorder()
			api.handleChangePassword(rec, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims)))

			if rec.Code != http.StatusUnauthorized || len(rec.Result().Cookies()) != 0 {
				t.Errorf("response = %d %s, cookies = %v, want 401 without a session", rec.Code, rec.Body.String(), rec.Result().Cookies())
			}
			var hash string
			var sessions int
			if err := database.QueryRow(`SELECT password_hash, (SELECT COUNT(*) FROM refresh_tokens WHERE user_id = users.id) FROM users WHERE id = $1`, user.ID).Scan(&hash, &sessions); err != nil {
				t.Fatal(err)
			}
			if hash != "owner-hash" || sessions != 0 {
				t.Errorf("reset password kept = %v, sessions = %d, want the reset password and no session", hash == "owner-hash", sessions)
			}
		})
	}
}
