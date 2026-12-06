package oauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"backend/internal/crypto"
	"backend/internal/observability"
	"backend/internal/version"
)

const testEncryptionKey = "0123456789abcdef0123456789abcdef"

func newTestCredentialSource(t *testing.T, httpClient *http.Client, configs map[string]ProviderConfig, providers ...string) *CredentialSource {
	t.Helper()
	enc, err := crypto.EncryptWithDomain("client-secret", testEncryptionKey, crypto.DomainOAuthClientSecret)
	if err != nil {
		t.Fatal(err)
	}
	credentials := make(map[string]Credentials, len(providers))
	for _, provider := range providers {
		credentials[provider] = Credentials{ClientID: "client-id", ClientSecretEnc: enc}
	}
	loader := func() (map[string]Credentials, error) { return credentials, nil }
	if httpClient == nil && configs == nil {
		return NewCredentialSource(loader, testEncryptionKey)
	}
	return newCredentialSourceWithClient(loader, testEncryptionKey, httpClient, configs)
}

func TestOneDriveOAuthFlow(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/me" {
			if r.Header.Get("Authorization") != "Bearer access-token" {
				t.Error("missing bearer token")
			}
			_, _ = io.WriteString(w, `{"displayName":"Ada Example","mail":"ada@example.test"}`)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.PostForm.Get("grant_type") == "authorization_code" {
			_, _ = io.WriteString(w, `{"access_token":"access-token","refresh_token":"refresh-token","expires_in":3600}`)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"refreshed-access","refresh_token":"rotated-refresh","expires_in":3600}`)
	}))
	defer server.Close()

	client := newTestCredentialSource(t, server.Client(), map[string]ProviderConfig{
		"onedrive": {
			AuthURL:     server.URL + "/authorize",
			TokenURL:    server.URL + "/token",
			UserInfoURL: server.URL + "/me",
			Scopes:      []string{"openid", "profile", "offline_access", "User.Read", "Files.ReadWrite.All"},
		},
	}, "onedrive")

	authURL, err := client.GetAuthURL("onedrive", "https://clumoove.example/api/oauth/callback", "csrf-state")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Host != strings.TrimPrefix(server.URL, "http://") || q.Get("state") != "csrf-state" || q.Get("scope") != "openid profile offline_access User.Read Files.ReadWrite.All" {
		t.Fatalf("unexpected OneDrive authorization URL: %s", authURL)
	}

	token, err := client.ExchangeCode(context.Background(), "onedrive", "code", "https://clumoove.example/api/oauth/callback")
	if err != nil || token.RefreshToken != "refresh-token" {
		t.Fatalf("ExchangeCode = %#v, %v", token, err)
	}
	refreshed, err := client.RefreshToken(context.Background(), "onedrive", "refresh-token")
	if err != nil || refreshed.RefreshToken != "rotated-refresh" {
		t.Fatalf("RefreshToken = %#v, %v", refreshed, err)
	}
	user, err := client.GetUserInfo(context.Background(), "onedrive", "access-token")
	if err != nil || user != "Ada Example" {
		t.Fatalf("GetUserInfo = %q, %v", user, err)
	}
}

func TestExchangeCodeDoesNotExposeProviderDescription(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"client_secret=leak-me"}`)
	}))
	defer server.Close()

	client := newTestCredentialSource(t, server.Client(), map[string]ProviderConfig{"google": {TokenURL: server.URL}}, "google")
	_, err := client.ExchangeCode(context.Background(), "google", "code", "https://clumoove.example/callback")
	if err == nil || err.Error() != "token exchange failed with status: 400" {
		t.Fatalf("ExchangeCode error = %v, want redacted status error", err)
	}
}

func TestRefreshTokenClassifiesAndPreserves(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		status    int
		response  string
		invalid   bool
		kind      string
		wantToken string
	}{
		{name: "preserves omitted refresh token", status: http.StatusOK, response: `{"access_token":"new-access","expires_in":3600}`, wantToken: "original-refresh"},
		{name: "invalid grant is permanent", status: http.StatusBadRequest, response: `{"error":"invalid_grant","error_description":"refresh_token=leak-me"}`, invalid: true, kind: "authentication"},
		{name: "rate limited is retryable", status: http.StatusTooManyRequests, response: `{"error":"temporarily_unavailable"}`, kind: "rate_limited"},
		{name: "server error is retryable", status: http.StatusBadGateway, response: `{"error":"server_error"}`, kind: "internal"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.response)
			}))
			defer server.Close()
			client := newTestCredentialSource(t, server.Client(), map[string]ProviderConfig{"google": {TokenURL: server.URL}}, "google")

			token, err := client.RefreshToken(context.Background(), "google", "original-refresh")
			if tc.status == http.StatusOK {
				if err != nil || token.RefreshToken != tc.wantToken {
					t.Fatalf("RefreshToken = %#v, %v", token, err)
				}
				return
			}
			if err == nil || errors.Is(err, ErrRefreshTokenInvalid) != tc.invalid {
				t.Fatalf("RefreshToken error = %v, invalid = %v, want %v", err, errors.Is(err, ErrRefreshTokenInvalid), tc.invalid)
			}
			if strings.Contains(err.Error(), "leak-me") {
				t.Fatalf("refresh error leaked provider description: %v", err)
			}
			if got := observability.ErrorKind(err); got != tc.kind {
				t.Fatalf("ErrorKind(%v) = %q, want %q", err, got, tc.kind)
			}
		})
	}
}

func TestGetUserInfoProviders(t *testing.T) {
	t.Parallel()
	var requestIssues []error
	var requestIssuesMu sync.Mutex
	recordIssue := func(format string, args ...any) {
		requestIssuesMu.Lock()
		defer requestIssuesMu.Unlock()
		requestIssues = append(requestIssues, fmt.Errorf(format, args...))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer access-token" {
			recordIssue("missing bearer token")
		}
		switch r.URL.Path {
		case "/dropbox":
			body, _ := io.ReadAll(r.Body)
			if r.Method != http.MethodPost || string(body) != "null" {
				recordIssue("Dropbox request = %s %q", r.Method, body)
			}
			_, _ = io.WriteString(w, `{"name":{"display_name":"Ada Dropbox"},"email":"ada@example.test"}`)
		case "/google":
			_, _ = io.WriteString(w, `{"name":"Ada Google","email":"ada@example.test"}`)
		case "/hidrive":
			_, _ = io.WriteString(w, `{"account":"ada","alias":"Ada HiDrive"}`)
		case "/onedrive":
			_, _ = io.WriteString(w, `{"displayName":"Ada OneDrive"}`)
		case "/box":
			if r.Method != http.MethodGet {
				recordIssue("Box request method = %s, want GET", r.Method)
			}
			_, _ = io.WriteString(w, `{"id":"11446498","type":"user","name":"Ada Box","login":"ada@example.test"}`)
		default:
			http.NotFound(w, r)
		}
	}))

	client := newTestCredentialSource(t, server.Client(), map[string]ProviderConfig{
		"dropbox":  {UserInfoURL: server.URL + "/dropbox"},
		"google":   {UserInfoURL: server.URL + "/google"},
		"hidrive":  {UserInfoURL: server.URL + "/hidrive"},
		"onedrive": {UserInfoURL: server.URL + "/onedrive"},
		"box":      {UserInfoURL: server.URL + "/box"},
	})
	for provider, want := range map[string]string{
		"dropbox":  "Ada Dropbox",
		"google":   "Ada Google",
		"hidrive":  "Ada HiDrive",
		"onedrive": "Ada OneDrive",
		"box":      "Ada Box",
	} {
		got, err := client.GetUserInfo(context.Background(), provider, "access-token")
		if err != nil || got != want {
			t.Errorf("GetUserInfo(%q) = %q, %v; want %q", provider, got, err, want)
		}
	}
	server.Close()
	requestIssuesMu.Lock()
	defer requestIssuesMu.Unlock()
	for _, issue := range requestIssues {
		t.Error(issue)
	}
}

func TestDecodeOAuthResponseLimit(t *testing.T) {
	t.Parallel()
	var response TokenResponse
	err := decodeOAuthResponse(strings.NewReader(`{"access_token":"`+strings.Repeat("x", int(maxOAuthResponseBodyBytes))+`"}`), &response)
	if err == nil {
		t.Fatal("decodeOAuthResponse accepted a response larger than the limit")
	}
}

func TestIsProvider(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{"dropbox", "google", "onedrive", "hidrive", "box"} {
		if !IsProvider(provider) {
			t.Errorf("IsProvider(%q) = false, want true", provider)
		}
	}
	if IsProvider("nextcloud") {
		t.Error("IsProvider(nextcloud) = true, want false")
	}
}

func TestBoxOAuthFlow(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/2.0/users/me" {
			if r.Header.Get("Authorization") != "Bearer box-access" {
				t.Errorf("Authorization = %q, want Bearer box-access", r.Header.Get("Authorization"))
			}
			_, _ = io.WriteString(w, `{"id":"11446498","type":"user","name":"","login":"ada@box.example"}`)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.PostForm.Get("grant_type") == "authorization_code" {
			_, _ = io.WriteString(w, `{"access_token":"box-access","refresh_token":"box-refresh-1","expires_in":3600}`)
			return
		}
		if r.PostForm.Get("grant_type") == "refresh_token" && r.PostForm.Get("refresh_token") == "box-refresh-1" {
			_, _ = io.WriteString(w, `{"access_token":"box-access-2","refresh_token":"box-refresh-2","expires_in":3600}`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
	}))
	defer server.Close()

	// Verify production Box providerConfig endpoints and omitted scopes.
	prodClient := newTestCredentialSource(t, nil, nil, "box")
	prodAuthURL, err := prodClient.GetAuthURL("box", "https://clumoove.example/api/oauth/callback", "csrf-state")
	if err != nil {
		t.Fatalf("GetAuthURL(box): %v", err)
	}
	pu, err := url.Parse(prodAuthURL)
	if err != nil {
		t.Fatal(err)
	}
	if pu.Scheme != "https" || pu.Host != "account.box.com" || pu.Path != "/api/oauth2/authorize" {
		t.Fatalf("unexpected Box auth URL base: %s", prodAuthURL)
	}
	if pu.Query().Get("scope") != "" {
		t.Fatalf("Box auth URL unexpectedly sent scope %q", pu.Query().Get("scope"))
	}

	client := newTestCredentialSource(t, server.Client(), map[string]ProviderConfig{
		"box": {
			AuthURL:     server.URL + "/api/oauth2/authorize",
			TokenURL:    server.URL + "/oauth2/token",
			UserInfoURL: server.URL + "/2.0/users/me",
		},
	}, "box")

	token, err := client.ExchangeCode(context.Background(), "box", "auth-code", "https://clumoove.example/api/oauth/callback")
	if err != nil || token.AccessToken != "box-access" || token.RefreshToken != "box-refresh-1" {
		t.Fatalf("ExchangeCode(box) = %#v, %v", token, err)
	}
	refreshed, err := client.RefreshToken(context.Background(), "box", "box-refresh-1")
	if err != nil || refreshed.AccessToken != "box-access-2" || refreshed.RefreshToken != "box-refresh-2" {
		t.Fatalf("RefreshToken(box) = %#v, %v", refreshed, err)
	}
	user, err := client.GetUserInfo(context.Background(), "box", "box-access")
	if err != nil || user != "ada@box.example" {
		t.Fatalf("GetUserInfo(box) fallback = %q, %v; want ada@box.example", user, err)
	}
}

func TestOAuthUserAgent(t *testing.T) {
	t.Parallel()
	var capturedUA string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"tok","token_type":"Bearer"}`)
	}))
	defer server.Close()

	client := newTestCredentialSource(t, server.Client(), map[string]ProviderConfig{
		"test": {TokenURL: server.URL},
	})

	req, err := http.NewRequest(http.MethodPost, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	wantUA := version.UserAgent()
	if capturedUA != wantUA {
		t.Errorf("OAuth client User-Agent = %q, want %q", capturedUA, wantUA)
	}
}

func TestDropboxAuthURLOfflineAccess(t *testing.T) {
	t.Parallel()
	creds := newTestCredentialSource(t, nil, nil, "dropbox", "google")

	dropboxURL, err := creds.GetAuthURL("dropbox", "https://clumoove.example/api/oauth/callback", "csrf-state")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dropboxURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if got := q.Get("token_access_type"); got != "offline" {
		t.Errorf("Dropbox token_access_type = %q, want %q", got, "offline")
	}
	if got := q.Get("response_type"); got != "code" {
		t.Errorf("Dropbox response_type = %q, want %q", got, "code")
	}
	if got := q.Get("client_id"); got != "client-id" {
		t.Errorf("Dropbox client_id = %q, want %q", got, "client-id")
	}
	if got := q.Get("state"); got != "csrf-state" {
		t.Errorf("Dropbox state = %q, want %q", got, "csrf-state")
	}
	if got := q.Get("redirect_uri"); got != "https://clumoove.example/api/oauth/callback" {
		t.Errorf("Dropbox redirect_uri = %q, want %q", got, "https://clumoove.example/api/oauth/callback")
	}

	googleURL, err := creds.GetAuthURL("google", "https://clumoove.example/api/oauth/callback", "csrf-state")
	if err != nil {
		t.Fatal(err)
	}
	uGoogle, err := url.Parse(googleURL)
	if err != nil {
		t.Fatal(err)
	}
	qGoogle := uGoogle.Query()
	if got := qGoogle.Get("token_access_type"); got != "" {
		t.Errorf("Google token_access_type = %q, want empty", got)
	}
	if got := qGoogle.Get("access_type"); got != "offline" {
		t.Errorf("Google access_type = %q, want %q", got, "offline")
	}
}
