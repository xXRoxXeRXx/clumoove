package oauth

import (
	"context"
	"encoding/base64"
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
			_, _ = io.WriteString(w, `{"account_id":"dbid:1","name":{"display_name":"Ada Dropbox"},"email":"ada@example.test"}`)
		case "/google":
			_, _ = io.WriteString(w, `{"id":"2","name":"Ada Google","email":"ada@example.test"}`)
		case "/hidrive":
			_, _ = io.WriteString(w, `{"account":"ada","alias":"Ada HiDrive"}`)
		case "/onedrive":
			_, _ = io.WriteString(w, `{"id":"4","displayName":"Ada OneDrive"}`)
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
	for provider, account := range map[string]Account{
		"dropbox":  {ID: "dbid:1", Name: "Ada Dropbox"},
		"google":   {ID: "2", Name: "Ada Google"},
		"hidrive":  {ID: "ada", Name: "Ada HiDrive"},
		"onedrive": {ID: "4", Name: "Ada OneDrive"},
		"box":      {ID: "11446498", Name: "Ada Box"},
	} {
		if got, err := client.GetAccount(context.Background(), provider, "access-token"); err != nil || got != account {
			t.Errorf("GetAccount(%q) = %+v, %v; want %+v", provider, got, err, account)
		}
		want := account.Name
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

func TestOneDriveOAuthProductionConfig(t *testing.T) {
	t.Parallel()
	creds := newTestCredentialSource(t, nil, nil, "onedrive")

	authURL, err := creds.GetAuthURL("onedrive", "https://clumoove.example/api/oauth/callback", "csrf-state")
	if err != nil {
		t.Fatalf("GetAuthURL(onedrive): %v", err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "https" || u.Host != "login.microsoftonline.com" || u.Path != "/common/oauth2/v2.0/authorize" {
		t.Fatalf("OneDrive AuthURL = %s, want https://login.microsoftonline.com/common/oauth2/v2.0/authorize", authURL)
	}
	q := u.Query()
	if got := q.Get("client_id"); got != "client-id" {
		t.Errorf("OneDrive client_id = %q, want %q", got, "client-id")
	}
	if got := q.Get("scope"); got != "openid profile offline_access User.Read Files.ReadWrite.All" {
		t.Errorf("OneDrive scope = %q, want %q", got, "openid profile offline_access User.Read Files.ReadWrite.All")
	}

	cfg, ok := providerConfigs["onedrive"]
	if !ok {
		t.Fatal("onedrive missing from providerConfigs")
	}
	if cfg.TokenURL != "https://login.microsoftonline.com/common/oauth2/v2.0/token" {
		t.Errorf("OneDrive TokenURL = %q, want common v2.0 token endpoint", cfg.TokenURL)
	}
	userInfoURL, err := url.Parse(cfg.UserInfoURL)
	if err != nil || userInfoURL.Scheme != "https" || userInfoURL.Host != "graph.microsoft.com" {
		t.Errorf("OneDrive UserInfoURL = %q, want https://graph.microsoft.com/...", cfg.UserInfoURL)
	}
}

func TestOneDriveOAuthOutlookOptInScopes(t *testing.T) {
	t.Parallel()
	creds := newTestCredentialSource(t, nil, nil, "onedrive", "google", "dropbox")

	const wantBase = "openid profile offline_access User.Read Files.ReadWrite.All"
	const wantWithOutlook = "openid profile offline_access User.Read Files.ReadWrite.All Calendars.Read Contacts.Read"

	t.Run("default without opt-in matches base scopes", func(t *testing.T) {
		authURL, err := creds.GetAuthURL("onedrive", "https://clumoove.example/api/oauth/callback", "csrf-state")
		if err != nil {
			t.Fatalf("GetAuthURL(onedrive): %v", err)
		}
		u, err := url.Parse(authURL)
		if err != nil {
			t.Fatal(err)
		}
		if got := u.Query().Get("scope"); got != wantBase {
			t.Fatalf("scope = %q, want %q", got, wantBase)
		}
	})

	t.Run("explicit opt-in false matches base scopes", func(t *testing.T) {
		authURL, err := creds.GetAuthURL("onedrive", "https://clumoove.example/api/oauth/callback", "csrf-state", WithOutlookScopes(false))
		if err != nil {
			t.Fatalf("GetAuthURL(onedrive, false): %v", err)
		}
		u, err := url.Parse(authURL)
		if err != nil {
			t.Fatal(err)
		}
		if got := u.Query().Get("scope"); got != wantBase {
			t.Fatalf("scope = %q, want %q", got, wantBase)
		}
	})

	t.Run("opt-in adds only read-only calendar and contact scopes", func(t *testing.T) {
		authURL, err := creds.GetAuthURL("onedrive", "https://clumoove.example/api/oauth/callback", "csrf-state", WithOutlookScopes(true))
		if err != nil {
			t.Fatalf("GetAuthURL(onedrive, true): %v", err)
		}
		u, err := url.Parse(authURL)
		if err != nil {
			t.Fatal(err)
		}
		got := u.Query().Get("scope")
		if got != wantWithOutlook {
			t.Fatalf("scope = %q, want %q", got, wantWithOutlook)
		}
		if strings.Contains(got, "Calendars.ReadWrite") || strings.Contains(got, "Contacts.ReadWrite") {
			t.Fatalf("scope unexpectedly contains write permissions: %q", got)
		}
	})

	t.Run("non-onedrive providers ignore outlook opt-in", func(t *testing.T) {
		dropboxURL, err := creds.GetAuthURL("dropbox", "https://clumoove.example/api/oauth/callback", "csrf-state", WithOutlookScopes(true))
		if err != nil {
			t.Fatalf("GetAuthURL(dropbox, true): %v", err)
		}
		du, err := url.Parse(dropboxURL)
		if err != nil {
			t.Fatal(err)
		}
		if got := du.Query().Get("scope"); got != "" {
			t.Fatalf("dropbox scope = %q, want empty", got)
		}

		googleURL, err := creds.GetAuthURL("google", "https://clumoove.example/api/oauth/callback", "csrf-state", WithOutlookScopes(true))
		if err != nil {
			t.Fatalf("GetAuthURL(google, true): %v", err)
		}
		gu, err := url.Parse(googleURL)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(gu.Query().Get("scope"), "Calendars.Read") || strings.Contains(gu.Query().Get("scope"), "Contacts.Read") {
			t.Fatalf("google scope unexpectedly includes Microsoft Graph scopes: %q", gu.Query().Get("scope"))
		}
	})
}

func TestExchangeCodeCapturesGrantedScopes(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"access-token","refresh_token":"refresh-token","expires_in":3600,"scope":"User.Read Files.ReadWrite.All Calendars.Read Contacts.Read"}`)
	}))
	defer server.Close()

	client := newTestCredentialSource(t, server.Client(), map[string]ProviderConfig{
		"onedrive": {TokenURL: server.URL},
	}, "onedrive")

	token, err := client.ExchangeCode(context.Background(), "onedrive", "code", "https://clumoove.example/api/oauth/callback")
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	wantScopes := []string{"User.Read", "Files.ReadWrite.All", "Calendars.Read", "Contacts.Read"}
	gotScopes := token.GrantedScopes()
	if strings.Join(gotScopes, " ") != strings.Join(wantScopes, " ") {
		t.Fatalf("GrantedScopes() = %v, want %v", gotScopes, wantScopes)
	}
}

func TestClassifyMicrosoftOAuthErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		provider    string
		errCode     string
		subError    string
		description string
		errorCodes  []int
		want        error
	}{
		{
			name:        "personal-only registration AADSTS50194",
			provider:    "onedrive",
			errCode:     "unauthorized_client",
			description: "AADSTS50194: Application is not configured as a multi-tenant application.",
			want:        ErrAccountTypeNotAllowed,
		},
		{
			name:        "personal-only registration AADSTS9002331",
			provider:    "onedrive",
			errCode:     "invalid_request",
			description: "AADSTS9002331: Application is configured for use by Microsoft Account users only.",
			want:        ErrAccountTypeNotAllowed,
		},
		{
			name:       "account type mismatch by numeric error code",
			provider:   "onedrive",
			errCode:    "invalid_grant",
			errorCodes: []int{50020},
			want:       ErrAccountTypeNotAllowed,
		},
		{
			name:        "account type mismatch unauthorized_client",
			provider:    "onedrive",
			errCode:     "unauthorized_client",
			description: "The client does not exist or is not enabled for consumers.",
			want:        ErrAccountTypeNotAllowed,
		},
		{
			name:        "admin consent required AADSTS90094",
			provider:    "onedrive",
			errCode:     "access_denied",
			description: "AADSTS90094: An administrator of Contoso has set a policy that prevents you from granting Clumoove the permissions it is requesting.",
			want:        ErrAdminConsentRequired,
		},
		{
			name:        "admin consent required AADSTS65001",
			provider:    "onedrive",
			errCode:     "invalid_grant",
			description: "AADSTS65001: The user or administrator has not consented to use the application.",
			want:        ErrAdminConsentRequired,
		},
		{
			name:       "admin consent required via suberror",
			provider:   "onedrive",
			errCode:    "interaction_required",
			subError:   "consent_required",
			errorCodes: []int{65001},
			want:       ErrAdminConsentRequired,
		},
		{
			name:     "admin consent required via error code",
			provider: "onedrive",
			errCode:  "consent_required",
			want:     ErrAdminConsentRequired,
		},
		{
			name:        "generic user cancellation is not misclassified",
			provider:    "onedrive",
			errCode:     "access_denied",
			description: "User cancelled the sign-in.",
			want:        nil,
		},
		{
			name:        "non-microsoft provider is not classified as microsoft error",
			provider:    "google",
			errCode:     "unauthorized_client",
			description: "AADSTS50194",
			want:        nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ClassifyProviderError(tc.provider, tc.errCode, tc.subError, tc.description, tc.errorCodes)
			if !errors.Is(got, tc.want) {
				t.Fatalf("ClassifyProviderError() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExchangeCodeClassifiesMicrosoftErrorsWithoutLeakingDescription(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		response string
		wantErr  error
	}{
		{
			name:     "registration mismatch",
			response: `{"error":"unauthorized_client","error_description":"AADSTS50194: secret tenant details","error_codes":[50194]}`,
			wantErr:  ErrAccountTypeNotAllowed,
		},
		{
			name:     "admin consent required",
			response: `{"error":"invalid_grant","suberror":"consent_required","error_description":"AADSTS90094: secret org policy","error_codes":[90094]}`,
			wantErr:  ErrAdminConsentRequired,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, tc.response)
			}))
			defer server.Close()

			client := newTestCredentialSource(t, server.Client(), map[string]ProviderConfig{"onedrive": {TokenURL: server.URL}}, "onedrive")
			_, err := client.ExchangeCode(context.Background(), "onedrive", "code", "https://clumoove.example/api/oauth/callback")
			if err == nil {
				t.Fatal("expected error")
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("errors.Is(%v, %v) = false", err, tc.wantErr)
			}
			if err.Error() != "token exchange failed with status: 400" {
				t.Fatalf("ExchangeCode error = %q, want redacted status error", err.Error())
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "AADSTS") {
				t.Fatalf("ExchangeCode leaked raw Azure description: %v", err)
			}
		})
	}
}

func TestSharePointOAuthReusesOneDriveCredentialsAndRequestsSitesScope(t *testing.T) {
	t.Parallel()
	if !IsProvider("sharepoint") {
		t.Fatal("IsProvider(\"sharepoint\") = false, want true")
	}

	// Only configure "onedrive" credentials; SharePoint must reuse them.
	creds := newTestCredentialSource(t, nil, nil, "onedrive")

	configured := creds.ConfiguredProviders()
	if !configured["sharepoint"] {
		t.Fatalf("ConfiguredProviders()[sharepoint] = false, want true when onedrive is configured")
	}

	authURL, err := creds.GetAuthURL("sharepoint", "https://clumoove.example/api/oauth/callback", "csrf-state")
	if err != nil {
		t.Fatalf("GetAuthURL(sharepoint): %v", err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "https" || u.Host != "login.microsoftonline.com" || u.Path != "/common/oauth2/v2.0/authorize" {
		t.Fatalf("SharePoint AuthURL = %s, want common v2.0 authorize endpoint", authURL)
	}
	q := u.Query()
	if got := q.Get("client_id"); got != "client-id" {
		t.Errorf("SharePoint client_id = %q, want %q", got, "client-id")
	}
	wantScope := "openid profile offline_access User.Read Files.ReadWrite.All Sites.ReadWrite.All"
	if got := q.Get("scope"); got != wantScope {
		t.Errorf("SharePoint scope = %q, want %q", got, wantScope)
	}
}

func TestGmailOAuthReusesGoogleCredentialsAndIsolatesMailScope(t *testing.T) {
	t.Parallel()
	if !IsProvider("gmail") {
		t.Fatal(`IsProvider("gmail") = false, want true`)
	}

	// Only configure "google" credentials; Gmail must reuse them.
	creds := newTestCredentialSource(t, nil, nil, "google")

	configured := creds.ConfiguredProviders()
	if !configured["gmail"] {
		t.Fatal("ConfiguredProviders()[gmail] = false, want true when google is configured")
	}

	unconfigured := newTestCredentialSource(t, nil, nil)
	if unconfigured.ConfiguredProviders()["gmail"] {
		t.Fatal("ConfiguredProviders()[gmail] = true, want false when google is not configured")
	}

	gmailAuthURL, err := creds.GetAuthURL("gmail", "https://clumoove.example/api/oauth/callback", "csrf-state")
	if err != nil {
		t.Fatalf("GetAuthURL(gmail): %v", err)
	}
	u, err := url.Parse(gmailAuthURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "https" || u.Host != "accounts.google.com" || u.Path != "/o/oauth2/v2/auth" {
		t.Fatalf("Gmail AuthURL = %s, want Google OAuth2 authorize endpoint", gmailAuthURL)
	}
	q := u.Query()
	if got := q.Get("client_id"); got != "client-id" {
		t.Errorf("Gmail client_id = %q, want %q", got, "client-id")
	}
	if got := q.Get("access_type"); got != "offline" {
		t.Errorf("Gmail access_type = %q, want offline", got)
	}
	if got := q.Get("prompt"); got != "consent" {
		t.Errorf("Gmail prompt = %q, want consent", got)
	}
	wantScope := "https://mail.google.com/ https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/userinfo.profile"
	if got := q.Get("scope"); got != wantScope {
		t.Errorf("Gmail scope = %q, want %q", got, wantScope)
	}

	// Existing Google connections must keep their original scopes without mail.google.com.
	googleAuthURL, err := creds.GetAuthURL("google", "https://clumoove.example/api/oauth/callback", "csrf-state")
	if err != nil {
		t.Fatalf("GetAuthURL(google): %v", err)
	}
	gu, err := url.Parse(googleAuthURL)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gu.Query().Get("scope"), "mail.google.com") {
		t.Errorf("Google scope unexpectedly contains mail.google.com: %q", gu.Query().Get("scope"))
	}

	// GetAccount for gmail must return the email address so XOAUTH2 uses the mailbox address.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gmail-access" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"id":"10987654321","name":"Ada Lovelace","email":"ada@gmail.com"}`)
	}))
	defer server.Close()

	gmailCfg := providerConfigs["gmail"]
	gmailCfg.UserInfoURL = server.URL
	gmailCreds := newTestCredentialSource(t, server.Client(), map[string]ProviderConfig{"gmail": gmailCfg}, "google")
	acct, err := gmailCreds.GetAccount(context.Background(), "gmail", "gmail-access")
	if err != nil {
		t.Fatalf("GetAccount(gmail): %v", err)
	}
	if acct.ID != "10987654321" || acct.Name != "ada@gmail.com" {
		t.Fatalf("GetAccount(gmail) = %+v, want ID=10987654321 Name=ada@gmail.com", acct)
	}
}

func TestUsesOAuth(t *testing.T) {
	t.Parallel()
	cases := []struct {
		provider string
		url      string
		want     bool
	}{
		{"gmail", "oauth://gmail", true},
		{"gmail", "OAUTH://GMAIL", true},
		{"gmail", "imaps://imap.gmail.com:993", false},
		{"gmail", "", false},
		{"google", "oauth://google", true},
		{"google", "", true},
		{"onedrive", "", true},
		{"sharepoint", "oauth://sharepoint/b!123", true},
		{"imap", "imaps://mail.example.com:993", false},
		{"nextcloud", "https://cloud.example.com", false},
	}
	for _, tc := range cases {
		if got := UsesOAuth(tc.provider, tc.url); got != tc.want {
			t.Errorf("UsesOAuth(%q, %q) = %v, want %v", tc.provider, tc.url, got, tc.want)
		}
	}
}

func makeTestJWT(t *testing.T, payloadJSON string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(payloadJSON))
	return header + "." + payload + ".signature"
}

func TestOutlookOAuthReusesOneDriveCredentialsAndRequestsIMAPScopeOnly(t *testing.T) {
	t.Parallel()
	if !IsProvider("outlook") {
		t.Fatal(`IsProvider("outlook") = false, want true`)
	}

	// Only configure "onedrive" credentials; Outlook must reuse them.
	creds := newTestCredentialSource(t, nil, nil, "onedrive")

	configured := creds.ConfiguredProviders()
	if !configured["outlook"] {
		t.Fatalf("ConfiguredProviders()[outlook] = false, want true when onedrive is configured")
	}

	authURL, err := creds.GetAuthURL("outlook", "https://clumoove.example/api/oauth/callback", "csrf-state")
	if err != nil {
		t.Fatalf("GetAuthURL(outlook): %v", err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "https" || u.Host != "login.microsoftonline.com" || u.Path != "/common/oauth2/v2.0/authorize" {
		t.Fatalf("Outlook AuthURL = %s, want common v2.0 authorize endpoint", authURL)
	}
	q := u.Query()
	if got := q.Get("client_id"); got != "client-id" {
		t.Errorf("Outlook client_id = %q, want %q", got, "client-id")
	}
	wantScope := "openid email offline_access https://outlook.office.com/IMAP.AccessAsUser.All"
	if got := q.Get("scope"); got != wantScope {
		t.Errorf("Outlook scope = %q, want %q", got, wantScope)
	}
	if strings.Contains(q.Get("scope"), "Files.ReadWrite") || strings.Contains(q.Get("scope"), "User.Read") {
		t.Errorf("Outlook scope unexpectedly includes Graph scopes: %q", q.Get("scope"))
	}

	// Existing OneDrive and SharePoint scopes must remain unchanged.
	odURL, err := creds.GetAuthURL("onedrive", "https://clumoove.example/api/oauth/callback", "csrf-state")
	if err != nil {
		t.Fatalf("GetAuthURL(onedrive): %v", err)
	}
	if strings.Contains(odURL, "IMAP.AccessAsUser.All") {
		t.Errorf("OneDrive auth URL unexpectedly includes IMAP scope: %s", odURL)
	}
	spURL, err := creds.GetAuthURL("sharepoint", "https://clumoove.example/api/oauth/callback", "csrf-state")
	if err != nil {
		t.Fatalf("GetAuthURL(sharepoint): %v", err)
	}
	if strings.Contains(spURL, "IMAP.AccessAsUser.All") {
		t.Errorf("SharePoint auth URL unexpectedly includes IMAP scope: %s", spURL)
	}
}

func TestOutlookOAuthRefreshKeepsIMAPScopeAndParsesIDTokenWithoutGraphCall(t *testing.T) {
	t.Parallel()
	var capturedRefreshScope string
	graphCalled := false

	idToken := makeTestJWT(t, `{"oid":"ms-oid-123","sub":"ms-sub-456","email":"alice@contoso.test","preferred_username":"alice@contoso.test"}`)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/me" {
			graphCalled = true
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			_, _ = io.WriteString(w, `{"access_token":"imap-access-1","refresh_token":"imap-refresh-1","expires_in":3600,"scope":"https://outlook.office.com/IMAP.AccessAsUser.All","id_token":"`+idToken+`"}`)
		case "refresh_token":
			capturedRefreshScope = r.PostForm.Get("scope")
			_, _ = io.WriteString(w, `{"access_token":"imap-access-2","refresh_token":"imap-refresh-2","expires_in":3600,"scope":"https://outlook.office.com/IMAP.AccessAsUser.All"}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	outlookScopes := []string{"openid", "email", "offline_access", "https://outlook.office.com/IMAP.AccessAsUser.All"}
	client := newTestCredentialSource(t, server.Client(), map[string]ProviderConfig{
		"outlook": {
			AuthURL:  server.URL + "/authorize",
			TokenURL: server.URL + "/token",
			Scopes:   outlookScopes,
		},
	}, "onedrive")

	token, err := client.ExchangeCode(context.Background(), "outlook", "auth-code", "https://clumoove.example/api/oauth/callback")
	if err != nil {
		t.Fatalf("ExchangeCode(outlook): %v", err)
	}
	if token.IDToken != idToken {
		t.Fatalf("TokenResponse.IDToken = %q, want %q", token.IDToken, idToken)
	}

	account, err := client.AccountFromToken(context.Background(), "outlook", token)
	if err != nil {
		t.Fatalf("AccountFromToken(outlook): %v", err)
	}
	if graphCalled {
		t.Fatal("AccountFromToken(outlook) must not call Microsoft Graph")
	}
	if account.ID != "ms-oid-123" || account.Name != "alice@contoso.test" {
		t.Fatalf("AccountFromToken(outlook) = %+v, want {ID:ms-oid-123 Name:alice@contoso.test}", account)
	}

	// Consumer Outlook.com id_token often populates preferred_username without oid.
	consumerToken := &TokenResponse{
		AccessToken: "imap-access",
		IDToken:     makeTestJWT(t, `{"sub":"msa-sub-789","preferred_username":"bob@outlook.com"}`),
	}
	consumerAccount, err := client.AccountFromToken(context.Background(), "outlook", consumerToken)
	if err != nil || consumerAccount.ID != "msa-sub-789" || consumerAccount.Name != "bob@outlook.com" {
		t.Fatalf("consumer AccountFromToken = %+v, %v", consumerAccount, err)
	}

	// Missing id_token or missing email address must fail cleanly.
	if _, err := client.AccountFromToken(context.Background(), "outlook", &TokenResponse{AccessToken: "tok"}); err == nil {
		t.Fatal("AccountFromToken(outlook) succeeded without id_token, want error")
	}
	if _, err := client.AccountFromToken(context.Background(), "outlook", &TokenResponse{
		AccessToken: "tok",
		IDToken:     makeTestJWT(t, `{"sub":"only-sub"}`),
	}); err == nil {
		t.Fatal("AccountFromToken(outlook) succeeded without mailbox email, want error")
	}

	refreshed, err := client.RefreshToken(context.Background(), "outlook", token.RefreshToken)
	if err != nil || refreshed.AccessToken != "imap-access-2" || refreshed.RefreshToken != "imap-refresh-2" {
		t.Fatalf("RefreshToken(outlook) = %+v, %v", refreshed, err)
	}
	wantScope := strings.Join(outlookScopes, " ")
	if capturedRefreshScope != wantScope {
		t.Fatalf("RefreshToken(outlook) scope = %q, want %q", capturedRefreshScope, wantScope)
	}
}

func TestClassifyMicrosoftOAuthErrorsForOutlook(t *testing.T) {
	t.Parallel()
	if got := ClassifyProviderError("outlook", "access_denied", "", "AADSTS90094: Admin consent required", nil); !errors.Is(got, ErrAdminConsentRequired) {
		t.Fatalf("ClassifyProviderError(outlook, AADSTS90094) = %v, want ErrAdminConsentRequired", got)
	}
	if got := ClassifyProviderError("outlook", "unauthorized_client", "", "AADSTS50194: single-tenant", nil); !errors.Is(got, ErrAccountTypeNotAllowed) {
		t.Fatalf("ClassifyProviderError(outlook, AADSTS50194) = %v, want ErrAccountTypeNotAllowed", got)
	}
}
