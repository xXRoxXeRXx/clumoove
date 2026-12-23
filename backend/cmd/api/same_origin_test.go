package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"backend/internal/crypto"
	"backend/internal/oauth"
)

func TestIsTrustedOrigin(t *testing.T) {
	cases := []struct {
		name    string
		trusted bool
		host    string
		xfHost  string
		xfProto string
		origin  string
		want    bool
	}{
		{name: "LAN HTTP with port", trusted: true, host: "192.168.1.5:8380", xfProto: "http", origin: "http://192.168.1.5:8380", want: true},
		{name: "without trusted proxy", host: "nas.local:3001", origin: "http://nas.local:3001", want: true},
		{name: "HTTPS behind proxy", trusted: true, host: "app.example.com", xfProto: "https", origin: "https://app.example.com", want: true},
		{name: "chained forwarded proto", trusted: true, host: "app.example.com", xfProto: "https, http", origin: "https://app.example.com", want: true},
		{name: "forwarded host", trusted: true, host: "frontend:3000", xfHost: "umbrel.local:8380", xfProto: "http", origin: "http://umbrel.local:8380", want: true},
		{name: "default port and case", trusted: true, host: "App.example.com:443", xfProto: "https", origin: "https://app.example.com", want: true},
		{name: "IPv6", trusted: true, host: "[fd00::1]:8380", xfProto: "http", origin: "http://[fd00::1]:8380", want: true},
		{name: "whitelisted cross-origin", trusted: true, host: "api.example.com", xfProto: "https", origin: "http://localhost:5173", want: true},

		{name: "other site", trusted: true, host: "192.168.1.5:8380", xfProto: "http", origin: "https://evil.example"},
		{name: "other port on same host", trusted: true, host: "192.168.1.5:8380", xfProto: "http", origin: "http://192.168.1.5:9000"},
		{name: "HTTP page against HTTPS site", trusted: true, host: "app.example.com", xfProto: "https", origin: "http://app.example.com"},
		{name: "host suffix", trusted: true, host: "app.example.com", xfProto: "https", origin: "https://app.example.com.evil.example"},
		{name: "forwarded host ignored without trusted proxy", host: "nas.local:3001", xfHost: "evil.example", origin: "http://evil.example"},
		{name: "path", host: "nas.local", origin: "http://nas.local/"},
		{name: "userinfo", host: "nas.local", origin: "http://user@nas.local"},
		{name: "opaque", host: "nas.local", origin: "null"},
		{name: "missing", host: "nas.local", origin: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/auth/refresh", nil)
			req.Host = tc.host
			if tc.xfHost != "" {
				req.Header.Set("X-Forwarded-Host", tc.xfHost)
			}
			if tc.xfProto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.xfProto)
			}
			if got := newTestServer(tc.trusted).isTrustedOrigin(req, tc.origin); got != tc.want {
				t.Fatalf("isTrustedOrigin(%q) = %v, want %v", tc.origin, got, tc.want)
			}
		})
	}
}

func TestSecureCookies(t *testing.T) {
	cases := []struct {
		name   string
		allow  bool
		proto  string
		origin string
		want   bool
	}{
		{name: "default over HTTP", proto: "http", want: true},
		{name: "opted in over HTTP", allow: true, proto: "http", want: false},
		{name: "opted in over HTTPS", allow: true, proto: "https", want: true},
		{name: "opted in with unreported scheme", allow: true, want: true},
		{name: "opted in with misreported HTTPS", allow: true, proto: "http", origin: "https://app.example.com", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(true)
			s.allowInsecureHTTPCookies = tc.allow
			req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
			if tc.proto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.proto)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if got := s.secureCookies(req); got != tc.want {
				t.Fatalf("secureCookies = %v, want %v", got, tc.want)
			}
		})
	}
}

// lanRequest is what the API receives from a default package install.
func lanRequest(method, target, origin string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	req.Host = "192.168.1.5:8380"
	req.Header.Set("X-Forwarded-Proto", "http")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	return req
}

func TestSessionEndpointsOnPlainHTTPInstall(t *testing.T) {
	s := newTestServer(true)
	s.allowInsecureHTTPCookies = true
	api := s.accounts()

	for name, handler := range map[string]http.HandlerFunc{"refresh": api.handleRefresh, "logout": api.handleLogout} {
		rec := httptest.NewRecorder()
		handler(rec, lanRequest(http.MethodPost, "/api/auth/"+name, "https://evil.example"))
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s from another site: status = %d, want 403", name, rec.Code)
		}
	}

	// Without a cookie, 401 shows that the origin check passed.
	rec := httptest.NewRecorder()
	api.handleRefresh(rec, lanRequest(http.MethodPost, "/api/auth/refresh", "http://192.168.1.5:8380"))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("same-origin refresh: status = %d, want 401", rec.Code)
	}

	rec = httptest.NewRecorder()
	api.handleLogout(rec, lanRequest(http.MethodPost, "/api/auth/logout", "http://192.168.1.5:8380"))
	if rec.Code != http.StatusOK {
		t.Fatalf("same-origin logout: status = %d, want 200", rec.Code)
	}
	if cookies := rec.Result().Cookies(); len(cookies) != 1 || cookies[0].Secure {
		t.Fatalf("logout cookies = %+v, want one clearable over HTTP", cookies)
	}
}

func TestOAuthOnPlainHTTPInstall(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	encSecret, err := crypto.EncryptWithDomain("secret", key, crypto.DomainOAuthClientSecret)
	if err != nil {
		t.Fatal(err)
	}
	s := newTestServer(true)
	s.allowInsecureHTTPCookies = true
	s.oauthCredentials = oauth.NewCredentialSource(func() (map[string]oauth.Credentials, error) {
		return map[string]oauth.Credentials{"onedrive": {ClientID: "id", ClientSecretEnc: encSecret}}, nil
	}, key)
	api := s.accounts()
	start := func(origin string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		api.handleOAuthAuth(rec, lanRequest(http.MethodGet, "/api/oauth/auth?provider=onedrive&purpose=connect&origin="+url.QueryEscape(origin), ""))
		return rec
	}

	if rec := start("https://evil.example"); rec.Code != http.StatusBadRequest {
		t.Fatalf("cross-origin start: status = %d, want 400", rec.Code)
	}

	const origin = "http://192.168.1.5:8380"
	rec := start(origin)
	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("same-origin start: status = %d, want 307: %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Secure || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("state cookies = %+v, want one non-Secure Lax cookie", cookies)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if got := loc.Query().Get("redirect_uri"); got != origin+"/api/oauth/callback" {
		t.Fatalf("redirect_uri = %q", got)
	}

	callback := lanRequest(http.MethodGet, "/api/oauth/callback?error=access_denied&state="+url.QueryEscape(loc.Query().Get("state")), "")
	callback.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	api.handleOAuthCallback(rec, callback)
	body := rec.Body.String()
	if !strings.Contains(body, `"targetOrigin":"`+origin+`"`) || !strings.Contains(body, string(ErrOauthCancelled)) {
		t.Fatalf("callback did not report to %s: %s", origin, body)
	}
}
