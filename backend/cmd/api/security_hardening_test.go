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

	"github.com/pquerna/otp/totp"
)

func TestClientIPUsesOnlyTrustedForwardedEntries(t *testing.T) {
	const peer = "172.18.0.5"
	tests := []struct {
		name    string
		hops    int
		headers []string
		want    string
	}{
		{"untrusted ignores header", 0, []string{"203.0.113.7"}, peer},
		{"one proxy", 1, []string{"203.0.113.7"}, "203.0.113.7"},
		{"one proxy ignores spoofed prefix", 1, []string{"1.1.1.1, 203.0.113.7"}, "203.0.113.7"},
		{"two proxies ignore spoofed prefix", 2, []string{"1.1.1.1, 203.0.113.7, 10.0.0.1"}, "203.0.113.7"},
		{"repeated header lines", 1, []string{"1.1.1.1", "203.0.113.7"}, "203.0.113.7"},
		{"chain shorter than expected", 2, []string{"1.1.1.1"}, peer},
		{"entry is not an address", 1, []string{"spoofed"}, peer},
		{"entry with port", 1, []string{"203.0.113.7:4711"}, "203.0.113.7"},
		{"missing header", 1, nil, peer},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = peer + ":5000"
			for _, value := range tt.headers {
				req.Header.Add("X-Forwarded-For", value)
			}
			if got := clientIPFor(req, tt.hops); got != tt.want {
				t.Fatalf("clientIPFor() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAllowedOriginsDropLocalhostInProduction(t *testing.T) {
	production := buildAllowedOrigins("https://app.example.test")
	if !production["https://app.example.test"] || len(production) != 1 {
		t.Fatalf("production origins = %v, want only the configured one", production)
	}
	if !buildAllowedOrigins("")["http://localhost:5173"] {
		t.Fatal("localhost must stay allowed without a configured origin")
	}
}

func TestLoginRevealsDisabledAccountOnlyWithValidPassword(t *testing.T) {
	store := newFakeUserStore()
	store.add(loginTestUser(t, func(u *db.User) { u.Active = false }))
	api := newFakeUserStoreAccountAPI(store)
	rec := httptest.NewRecorder()
	body := `{"email":"` + loginTestUser(t, nil).Email + `","password":"definitely-wrong-password"}`
	api.handleLogin(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body)))
	assertAPIResponseError(t, rec, http.StatusUnauthorized, ErrCredentialsInvalid, "disabled account, wrong password")
}

func TestTOTPCodeCannotBeReplayed(t *testing.T) {
	database := setupChangePassword2FATestDB(t)
	defer database.Close()
	api := newTOTPVerificationAPI(database)
	user := setupTOTPVerificationUser(t, database, 0, nil)
	code, err := totp.GenerateCode(totpVerificationTestSecret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	login, disable := totpEntryPoints[0], totpEntryPoints[1]
	if rec := login.call(t, api, user, code); rec.Code != login.successStatus {
		t.Fatalf("first use status = %d: %s", rec.Code, rec.Body)
	}
	assertAPIResponseError(t, login.call(t, api, user, code), login.invalidStatus, ErrTotpInvalidCode, "replayed login")
	assertAPIResponseError(t, disable.call(t, api, user, code), disable.invalidStatus, ErrTotpInvalidCode, "replayed disable")
}

func TestTOTPRejectsSuspendedAccount(t *testing.T) {
	database := setupChangePassword2FATestDB(t)
	defer database.Close()
	api := newTOTPVerificationAPI(database)
	user := setupTOTPVerificationUser(t, database, 0, nil)
	if _, err := database.Exec(`UPDATE users SET active = FALSE WHERE id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	code, _ := totp.GenerateCode(totpVerificationTestSecret, time.Now())
	assertAPIResponseError(t, totpEntryPoints[0].call(t, api, user, code), http.StatusForbidden, ErrUserDisabled, "suspended")
}

func TestPasswordChangeRevokesOldTokensAndKeepsCaller(t *testing.T) {
	database := setupChangePassword2FATestDB(t)
	defer database.Close()
	user := createChangePasswordTestUser(t, database, false)
	if _, err := database.Exec(`UPDATE users SET must_change_password = FALSE WHERE id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	api := newTOTPVerificationAPI(database)
	oldToken, err := auth.GenerateAccessToken(user, api.jwtSecret)
	if err != nil {
		t.Fatal(err)
	}
	protected := auth.AuthMiddleware(database, api.jwtSecret)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	status := func(token string) int {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		protected.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := status(oldToken); got != http.StatusNoContent {
		t.Fatalf("token before change: status = %d", got)
	}

	body := `{"current_password":"initial-password-123","new_password":"BrandNewPassword-456","confirm_password":"BrandNewPassword-456"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/change-password", strings.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: user.ID}))
	rec := httptest.NewRecorder()
	api.handleChangePassword(rec, req)
	var response struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("change password: status = %d, err = %v, body = %s", rec.Code, err, rec.Body)
	}
	if got := status(oldToken); got != http.StatusUnauthorized {
		t.Errorf("old token after change: status = %d, want 401", got)
	}
	if got := status(response.AccessToken); got != http.StatusNoContent {
		t.Errorf("reissued token: status = %d, want 204", got)
	}
}

// blockingSettings holds the mailer lookup until the test releases it.
type blockingSettings struct {
	fakeSettingsStore
	started, release chan struct{}
}

func (b *blockingSettings) GetInstanceSMTPSettings() (*db.InstanceSMTPSettings, error) {
	close(b.started)
	<-b.release
	return b.fakeSettingsStore.GetInstanceSMTPSettings()
}

func TestForgotPasswordRespondsBeforeDelivery(t *testing.T) {
	settings := &blockingSettings{started: make(chan struct{}), release: make(chan struct{})}
	api := newFakeUserStoreAccountAPI(newFakeUserStore())
	api.settings = settings
	rec := httptest.NewRecorder()
	// This returns only if the handler does not wait for the blocked delivery.
	api.handleForgotPassword(rec, httptest.NewRequest(http.MethodPost, "/api/auth/forgot-password", strings.NewReader(`{"email":"a@example.test"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	select {
	case <-settings.started:
	case <-time.After(5 * time.Second):
		t.Fatal("delivery was never started")
	}
	close(settings.release)
}
