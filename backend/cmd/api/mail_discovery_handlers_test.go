package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"backend/internal/auth"
	"backend/internal/maildiscovery"
)

type denyMailRateLimiter struct{}

func (denyMailRateLimiter) Allow(context.Context, string, string, int, time.Duration) bool {
	return false
}

type stubMailDNS struct {
	srv map[string][]*net.SRV
	mx  map[string][]*net.MX
}

func (s *stubMailDNS) LookupSRV(_ context.Context, service, proto, name string) (string, []*net.SRV, error) {
	recs, ok := s.srv["_"+service+"._"+proto+"."+name]
	if !ok {
		return "", nil, &net.DNSError{IsNotFound: true}
	}
	return "", recs, nil
}

func (s *stubMailDNS) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	recs, ok := s.mx[name]
	if !ok {
		return nil, &net.DNSError{IsNotFound: true}
	}
	return recs, nil
}

func TestHandleMailPresets(t *testing.T) {
	server := &APIServer{rateLimiter: allowAllFileRateLimiter{}}

	t.Run("requires authentication", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/mail/presets", nil)
		rec := httptest.NewRecorder()
		server.connectionProfiles().handleMailPresets(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("returns selectable presets without custom-host webhosters", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/mail/presets", nil)
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
		rec := httptest.NewRecorder()
		server.connectionProfiles().handleMailPresets(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var resp mailPresetsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(resp.Presets) == 0 {
			t.Fatal("expected presets")
		}
		ids := make(map[string]maildiscovery.Preset, len(resp.Presets))
		for _, p := range resp.Presets {
			ids[p.ID] = p
		}
		if _, ok := ids["gmx"]; !ok {
			t.Fatal("expected gmx preset")
		}
		if _, ok := ids["t-online"]; !ok {
			t.Fatal("expected t-online preset")
		}
		if _, ok := ids["all_inkl"]; ok {
			t.Fatal("all_inkl must not be in selectable presets")
		}
		if _, ok := ids["netcup"]; ok {
			t.Fatal("netcup must not be in selectable presets")
		}
	})
}

func TestHandleMailDiscover(t *testing.T) {
	t.Run("requires authentication", func(t *testing.T) {
		server := &APIServer{rateLimiter: allowAllFileRateLimiter{}}
		req := httptest.NewRequest(http.MethodPost, "/api/mail/discover", strings.NewReader(`{"domain":"gmx.de"}`))
		rec := httptest.NewRecorder()
		server.connectionProfiles().handleMailDiscover(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("enforces dedicated rate limit", func(t *testing.T) {
		server := &APIServer{rateLimiter: denyMailRateLimiter{}}
		req := httptest.NewRequest(http.MethodPost, "/api/mail/discover", strings.NewReader(`{"domain":"gmx.de"}`))
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
		rec := httptest.NewRecorder()
		server.connectionProfiles().handleMailDiscover(rec, req)

		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", rec.Code)
		}
		var errResp struct {
			ErrorCode APIErrorCode `json:"error_code"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &errResp)
		if errResp.ErrorCode != ErrRateLimited {
			t.Fatalf("error_code = %q, want %q", errResp.ErrorCode, ErrRateLimited)
		}
	})

	t.Run("rejects full email addresses and malformed domains with typed APIErrorCode", func(t *testing.T) {
		server := &APIServer{rateLimiter: allowAllFileRateLimiter{}}
		for _, bad := range []string{"alice@gmx.de", "https://gmx.de", "gmx.de:993", "gmx.de/path", "127.0.0.1", " gmx.de", ""} {
			body, _ := json.Marshal(mailDiscoverRequest{Domain: bad})
			req := httptest.NewRequest(http.MethodPost, "/api/mail/discover", bytes.NewReader(body))
			req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
			rec := httptest.NewRecorder()
			server.connectionProfiles().handleMailDiscover(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("domain %q: status = %d, want 400", bad, rec.Code)
			}
			var errResp struct {
				ErrorCode APIErrorCode `json:"error_code"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &errResp)
			if errResp.ErrorCode != ErrMailDomainInvalid {
				t.Fatalf("domain %q: error_code = %q, want %q", bad, errResp.ErrorCode, ErrMailDomainInvalid)
			}
		}
	})

	t.Run("rejects unknown JSON fields such as email with INVALID_BODY", func(t *testing.T) {
		server := &APIServer{rateLimiter: allowAllFileRateLimiter{}}
		req := httptest.NewRequest(http.MethodPost, "/api/mail/discover", strings.NewReader(`{"domain":"gmx.de","email":"alice@gmx.de"}`))
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
		rec := httptest.NewRecorder()
		server.connectionProfiles().handleMailDiscover(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		var errResp struct {
			ErrorCode APIErrorCode `json:"error_code"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &errResp)
		if errResp.ErrorCode != ErrInvalidBody {
			t.Fatalf("error_code = %q, want %q", errResp.ErrorCode, ErrInvalidBody)
		}
	})

	t.Run("resolves curated domain, SRV, MX, and HTTPS Autoconfig through HTTP seam", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/mail/config-v1.1.xml" {
				_, _ = w.Write([]byte(`<clientConfig version="1.1"><emailProvider><incomingServer type="imap"><hostname>imap.auto.test</hostname><port>993</port><socketType>SSL</socketType></incomingServer></emailProvider></clientConfig>`))
				return
			}
			http.NotFound(w, r)
		}))
		defer ts.Close()
		targetURL, _ := url.Parse(ts.URL)

		dns := &stubMailDNS{
			srv: map[string][]*net.SRV{
				"_imaps._tcp.srv.test": {{Target: "mail.srv.test.", Port: 993, Priority: 10}},
			},
			mx: map[string][]*net.MX{
				"allinkl.test": {{Host: "w0123456.kasserver.com.", Pref: 10}},
				"gsuite.test":  {{Host: "aspmx.l.google.com.", Pref: 10}},
			},
		}

		svc := maildiscovery.NewService(
			maildiscovery.WithDNSResolver(dns),
			maildiscovery.WithHostValidator(func(context.Context, string) error { return nil }),
			maildiscovery.WithHTTPClientFactory(func(_ context.Context, rawURL string) (*http.Client, error) {
				if strings.Contains(rawURL, "miss.test") {
					return nil, errors.New("unreachable")
				}
				return &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						cloned := req.Clone(req.Context())
						cloned.URL.Scheme = targetURL.Scheme
						cloned.URL.Host = targetURL.Host
						return ts.Client().Transport.RoundTrip(cloned)
					}),
				}, nil
			}),
		)

		server := &APIServer{
			rateLimiter:   allowAllFileRateLimiter{},
			mailDiscovery: svc,
		}

		callDiscover := func(domain string) maildiscovery.Result {
			t.Helper()
			body, _ := json.Marshal(mailDiscoverRequest{Domain: domain})
			req := httptest.NewRequest(http.MethodPost, "/api/mail/discover", bytes.NewReader(body))
			req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
			rec := httptest.NewRecorder()
			server.connectionProfiles().handleMailDiscover(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("discover(%q): status = %d, body = %s", domain, rec.Code, rec.Body.String())
			}
			var res maildiscovery.Result
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Fatalf("discover(%q): decode error: %v", domain, err)
			}
			return res
		}

		// Step 1: curated domain
		if got := callDiscover("gmx.de"); !got.Found || got.Source != maildiscovery.SourcePreset || got.Host != "imap.gmx.net" {
			t.Fatalf("gmx.de = %+v", got)
		}
		// Step 2: SRV
		if got := callDiscover("srv.test"); !got.Found || got.Source != maildiscovery.SourceSRV || got.Host != "mail.srv.test" {
			t.Fatalf("srv.test = %+v", got)
		}
		// Step 3: MX account-specific derivation + OAuth recommendation
		if got := callDiscover("allinkl.test"); !got.Found || got.Source != maildiscovery.SourceMX || got.Host != "w0123456.kasserver.com" || got.HintKey != "all_inkl_username" {
			t.Fatalf("allinkl.test = %+v", got)
		}
		if got := callDiscover("gsuite.test"); !got.Found || got.Source != maildiscovery.SourceMX || got.RecommendedOAuthProvider != "gmail" {
			t.Fatalf("gsuite.test = %+v", got)
		}
		// Step 4: HTTPS Autoconfig
		if got := callDiscover("auto.test"); !got.Found || got.Source != maildiscovery.SourceAutoconfig || got.Host != "imap.auto.test" {
			t.Fatalf("auto.test = %+v", got)
		}
		// Miss -> HTTP 200 with found: false
		if got := callDiscover("miss.test"); got.Found {
			t.Fatalf("miss.test = %+v, want found:false", got)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
