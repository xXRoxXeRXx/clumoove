package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"backend/internal/auth"
	"backend/internal/crypto"
	"backend/internal/oauth"
	"backend/internal/storage"
)

func TestConnectAcceptsFileStorageAsMailTarget(t *testing.T) {
	for _, tt := range []struct {
		source, target string
		refused        bool
	}{
		{"imap", "imap", false},
		{"imap", "nextcloud", false},
		{"nextcloud", "imap", true},
	} {
		t.Run(tt.source+" to "+tt.target, func(t *testing.T) {
			server := &APIServer{
				encryptionKey: "01234567890123456789012345678901",
				rateLimiter:   allowAllFileRateLimiter{},
				providerFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (profileProvider, error) {
					return &stubIMAPConnectProvider{}, nil
				},
			}
			urls := map[string]string{"imap": "imaps://mail.example.test:993", "nextcloud": "https://cloud.example.test"}
			body, _ := json.Marshal(ConnectRequest{
				SourceProvider: tt.source, SourceURL: urls[tt.source], SourceUsername: "a@example.test", SourcePassword: "secret",
				TargetProvider: tt.target, TargetURL: urls[tt.target], TargetUsername: "b@example.test", TargetPassword: "secret",
			})
			req := httptest.NewRequest(http.MethodPost, "/api/migration/connect", bytes.NewReader(body))
			req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
			rec := httptest.NewRecorder()
			server.migrations().handleConnect(rec, req)

			var answer struct {
				Success bool         `json:"success"`
				Code    APIErrorCode `json:"error_code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
				t.Fatal(err)
			}
			if answer.Success == tt.refused || tt.refused && answer.Code != ErrInvalidResourceType {
				t.Fatalf("answer = %s, want refused = %v", rec.Body, tt.refused)
			}
		})
	}
}

func TestGmailCallbackNeedsTheMailboxAddress(t *testing.T) {
	origins := allowedOrigins
	allowedOrigins = map[string]bool{"http://localhost:5173": true}
	t.Cleanup(func() { allowedOrigins = origins })
	const key = "0123456789abcdef0123456789abcdef"
	secret, err := crypto.EncryptWithDomain("secret", key, crypto.DomainOAuthClientSecret)
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		status   int
		userInfo string
		want     string
	}{
		"address":     {http.StatusOK, `{"id":"1","email":"ada@gmail.com","name":"Ada"}`, `"username":"ada@gmail.com"`},
		"only a name": {http.StatusOK, `{"id":"1","name":"Ada"}`, `"errorCode":"` + string(ErrOauthExchangeFailed) + `"`},
		"no answer":   {http.StatusInternalServerError, ``, `"errorCode":"` + string(ErrOauthExchangeFailed) + `"`},
	} {
		t.Run(name, func(t *testing.T) {
			google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/token" {
					_, _ = io.WriteString(w, `{"access_token":"tok","refresh_token":"ref","expires_in":3600,"scope":"https://mail.google.com/"}`)
					return
				}
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.userInfo)
			}))
			defer google.Close()
			credentials := oauth.NewCredentialSource(func() (map[string]oauth.Credentials, error) {
				return map[string]oauth.Credentials{"google": {ClientID: "client", ClientSecretEnc: secret}}, nil
			}, key, oauth.WithProviderConfigForTest("gmail", oauth.ProviderConfig{
				TokenURL: google.URL + "/token", UserInfoURL: google.URL + "/userinfo", Scopes: []string{"https://mail.google.com/"},
			}))
			query := url.Values{"code": {"code"}, "state": {"csrf:gmail:connect:http://localhost:5173"}}
			req := httptest.NewRequest(http.MethodGet, "/api/oauth/callback?"+query.Encode(), nil)
			req.AddCookie(&http.Cookie{Name: "oauth_state", Value: "csrf"})
			rec := httptest.NewRecorder()
			(&APIServer{oauthCredentials: credentials}).accounts().handleOAuthCallback(rec, req)
			if body := rec.Body.String(); !strings.Contains(body, tt.want) || strings.Contains(body, "OAuth User") {
				t.Fatalf("body lacks %s: %s", tt.want, body)
			}
		})
	}
}

// Outlook only names the mailbox address, never an account ID.
func TestOutlookBackupAccountIsItsMailbox(t *testing.T) {
	for _, tt := range []struct {
		recorded, now string
		same          bool
	}{
		{"ada@outlook.com", "Ada@Outlook.com", true},
		{"ada@outlook.com", "grace@outlook.com", false},
		{"OAuth User", "OAuth User", false},
	} {
		err := backupSide{provider: "outlook", username: tt.recorded}.sameAccount(oauth.Account{Name: tt.now}, false, false)
		if (err == nil) != tt.same {
			t.Errorf("%s and %s: err = %v, want same = %v", tt.recorded, tt.now, err, tt.same)
		}
	}
}
