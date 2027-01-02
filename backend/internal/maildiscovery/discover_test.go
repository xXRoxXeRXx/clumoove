package maildiscovery

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type stubDNS struct {
	srv      map[string][]*net.SRV
	mx       map[string][]*net.MX
	srvErr   error
	mxErr    error
	srvCalls int
	mxCalls  int
}

func (s *stubDNS) LookupSRV(_ context.Context, service, proto, name string) (string, []*net.SRV, error) {
	s.srvCalls++
	if s.srvErr != nil {
		return "", nil, s.srvErr
	}
	key := "_" + service + "._" + proto + "." + name
	recs, ok := s.srv[key]
	if !ok {
		return "", nil, &net.DNSError{IsNotFound: true}
	}
	return "", recs, nil
}

func (s *stubDNS) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	s.mxCalls++
	if s.mxErr != nil {
		return nil, s.mxErr
	}
	recs, ok := s.mx[name]
	if !ok {
		return nil, &net.DNSError{IsNotFound: true}
	}
	return recs, nil
}

func allowAllHosts(_ context.Context, _ string) error { return nil }

func blockHost(blocked string) HostValidator {
	return func(_ context.Context, host string) error {
		if strings.EqualFold(host, blocked) {
			return errors.New("blocked by SSRF policy")
		}
		return nil
	}
}

func noHTTP(_ context.Context, _ string) (*http.Client, error) {
	return nil, errors.New("no http in test")
}

func TestSelectablePresetsContract(t *testing.T) {
	presets := SelectablePresets()
	if len(presets) == 0 {
		t.Fatal("expected non-empty selectable presets")
	}

	seenIDs := make(map[string]bool, len(presets))
	for _, p := range presets {
		if p.ID == "" || p.Name == "" {
			t.Fatalf("preset missing id or name: %+v", p)
		}
		if seenIDs[p.ID] {
			t.Fatalf("duplicate preset id: %s", p.ID)
		}
		seenIDs[p.ID] = true

		if !isValidHostname(p.Host) {
			t.Fatalf("preset %s has invalid fixed host %q", p.ID, p.Host)
		}
		if !isValidPort(p.Port) {
			t.Fatalf("preset %s has invalid port %d", p.ID, p.Port)
		}
		if p.TLSMode != TLSModeImplicit && p.TLSMode != TLSModeStartTLS {
			t.Fatalf("preset %s has invalid tls_mode %q", p.ID, p.TLSMode)
		}
	}

	for _, forbidden := range []string{"all_inkl", "netcup", "hosteurope", "google_workspace", "microsoft_365"} {
		if seenIDs[forbidden] {
			t.Fatalf("custom-host or OAuth entry %q must not be in SelectablePresets()", forbidden)
		}
	}
	for _, required := range []string{"t-online", "gmx", "webde", "freenet", "1und1", "vodafone", "bluewin", "mailbox_org", "posteo", "ionos", "strato", "hetzner", "domainfactory", "mittwald", "icloud", "yahoo"} {
		if !seenIDs[required] {
			t.Fatalf("expected preset %q in SelectablePresets()", required)
		}
	}
}

func TestValidateDomain(t *testing.T) {
	valid := map[string]string{
		"gmx.de":          "gmx.de",
		"EXAMPLE.COM":     "example.com",
		"sub.example.org": "sub.example.org",
		"a-1.b-2.de":      "a-1.b-2.de",
	}
	for in, want := range valid {
		got, err := ValidateDomain(in)
		if err != nil || got != want {
			t.Fatalf("ValidateDomain(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}

	invalid := []string{
		"",
		"alice@gmx.de",
		"https://gmx.de",
		"gmx.de/path",
		"gmx.de:993",
		" gmx.de",
		"gmx.de ",
		"gmx .de",
		"localhost",
		"127.0.0.1",
		"192.168.1.1",
		".gmx.de",
		"gmx.de.",
		"gmx..de",
		"-gmx.de",
		"gmx-.de",
		"gmx.123",
	}
	for _, in := range invalid {
		if got, err := ValidateDomain(in); err == nil {
			t.Fatalf("ValidateDomain(%q) = %q, want error", in, got)
		}
	}
}

func TestDiscoverStep1CuratedDomainMapZeroNetwork(t *testing.T) {
	dns := &stubDNS{}
	httpCalled := false
	svc := NewService(
		WithDNSResolver(dns),
		WithHostValidator(allowAllHosts),
		WithHTTPClientFactory(func(context.Context, string) (*http.Client, error) {
			httpCalled = true
			return nil, errors.New("unexpected http")
		}),
	)

	cases := []struct {
		domain     string
		wantHost   string
		wantHint   HintKey
		wantOAuth  OAuthProvider
		wantSource DiscoverySource
	}{
		{"gmx.at", "imap.gmx.net", HintGMXWebDEIMAPEnable, OAuthProviderNone, SourcePreset},
		{"web.de", "imap.web.de", HintGMXWebDEIMAPEnable, OAuthProviderNone, SourcePreset},
		{"t-online.de", "secureimap.t-online.de", HintTOnlineEmailPassword, OAuthProviderNone, SourcePreset},
		{"magenta.de", "secureimap.t-online.de", HintTOnlineEmailPassword, OAuthProviderNone, SourcePreset},
		{"posteo.ch", "posteo.de", HintNone, OAuthProviderNone, SourcePreset},
		{"mailbox.org", "imap.mailbox.org", HintNone, OAuthProviderNone, SourcePreset},
		{"me.com", "imap.mail.me.com", HintAppPasswordRequired, OAuthProviderNone, SourcePreset},
		{"yahoo.de", "imap.mail.yahoo.com", HintAppPasswordRequired, OAuthProviderNone, SourcePreset},
		{"gmail.com", "imap.gmail.com", HintNone, OAuthProviderGmail, SourcePreset},
		{"outlook.de", "outlook.office365.com", HintNone, OAuthProviderOutlook, SourcePreset},
	}

	for _, tc := range cases {
		res, err := svc.Discover(context.Background(), tc.domain)
		if err != nil {
			t.Fatalf("Discover(%q) unexpected error: %v", tc.domain, err)
		}
		if !res.Found || res.Source != tc.wantSource || res.Host != tc.wantHost || res.HintKey != tc.wantHint || res.RecommendedOAuthProvider != tc.wantOAuth {
			t.Fatalf("Discover(%q) = %+v", tc.domain, res)
		}
	}
	if dns.srvCalls != 0 || dns.mxCalls != 0 || httpCalled {
		t.Fatalf("curated domain matches must not touch network (srv=%d mx=%d http=%v)", dns.srvCalls, dns.mxCalls, httpCalled)
	}
}

func TestDiscoverStep2SRVPriorityAndSSRF(t *testing.T) {
	t.Run("prefers _imaps._tcp over _imap._tcp and honors priority/weight", func(t *testing.T) {
		dns := &stubDNS{
			srv: map[string][]*net.SRV{
				"_imaps._tcp.custom.test": {
					{Target: "backup.custom.test.", Port: 993, Priority: 20, Weight: 10},
					{Target: "primary.custom.test.", Port: 993, Priority: 10, Weight: 5},
					{Target: "weighted.custom.test.", Port: 993, Priority: 10, Weight: 50},
				},
				"_imap._tcp.custom.test": {
					{Target: "starttls.custom.test.", Port: 143, Priority: 1, Weight: 10},
				},
			},
		}
		svc := NewService(WithDNSResolver(dns), WithHostValidator(allowAllHosts), WithHTTPClientFactory(noHTTP))
		res, err := svc.Discover(context.Background(), "custom.test")
		if err != nil {
			t.Fatalf("Discover error: %v", err)
		}
		if !res.Found || res.Source != SourceSRV || res.Host != "weighted.custom.test" || res.Port != 993 || res.TLSMode != TLSModeImplicit {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("ignores dot target and falls back to _imap._tcp STARTTLS", func(t *testing.T) {
		dns := &stubDNS{
			srv: map[string][]*net.SRV{
				"_imaps._tcp.starttls.test": {{Target: ".", Port: 0, Priority: 0}},
				"_imap._tcp.starttls.test":  {{Target: "mail.starttls.test.", Port: 143, Priority: 10}},
			},
		}
		svc := NewService(WithDNSResolver(dns), WithHostValidator(allowAllHosts), WithHTTPClientFactory(noHTTP))
		res, err := svc.Discover(context.Background(), "starttls.test")
		if err != nil {
			t.Fatalf("Discover error: %v", err)
		}
		if !res.Found || res.Source != SourceSRV || res.Host != "mail.starttls.test" || res.Port != 143 || res.TLSMode != TLSModeStartTLS {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("rejects SSRF-blocked SRV target", func(t *testing.T) {
		dns := &stubDNS{
			srv: map[string][]*net.SRV{
				"_imaps._tcp.internal.test": {{Target: "internal.lan.", Port: 993, Priority: 10}},
			},
		}
		svc := NewService(WithDNSResolver(dns), WithHostValidator(blockHost("internal.lan")), WithHTTPClientFactory(noHTTP))
		res, err := svc.Discover(context.Background(), "internal.test")
		if err != nil {
			t.Fatalf("Discover error: %v", err)
		}
		if res.Found {
			t.Fatalf("expected SSRF-blocked SRV target to be rejected, got %+v", res)
		}
	})
}

func TestDiscoverStep3MXHeuristicsAndPrecedence(t *testing.T) {
	t.Run("SRV takes precedence over MX", func(t *testing.T) {
		dns := &stubDNS{
			srv: map[string][]*net.SRV{
				"_imaps._tcp.both.test": {{Target: "imap.both.test.", Port: 993, Priority: 10}},
			},
			mx: map[string][]*net.MX{
				"both.test": {{Host: "mx00.kundenserver.de.", Pref: 10}},
			},
		}
		svc := NewService(WithDNSResolver(dns), WithHostValidator(allowAllHosts), WithHTTPClientFactory(noHTTP))
		res, err := svc.Discover(context.Background(), "both.test")
		if err != nil {
			t.Fatalf("Discover error: %v", err)
		}
		if !res.Found || res.Source != SourceSRV || res.Host != "imap.both.test" {
			t.Fatalf("expected SRV precedence, got %+v", res)
		}
	})

	cases := []struct {
		name      string
		mxHost    string
		wantHost  string
		wantProv  string
		wantHint  HintKey
		wantOAuth OAuthProvider
	}{
		{"IONOS", "mx00.kundenserver.de.", "imap.ionos.de", "IONOS", HintNone, OAuthProviderNone},
		{"STRATO", "smtpin.rzone.de.", "imap.strato.de", "STRATO", HintNone, OAuthProviderNone},
		{"Hetzner", "mail.your-server.de.", "mail.your-server.de", "Hetzner", HintNone, OAuthProviderNone},
		{"DomainFactory", "mx01.ispgateway.de.", "sslmailpool.ispgateway.de", "DomainFactory", HintNone, OAuthProviderNone},
		{"Mittwald", "mx.agenturserver.de.", "mail.agenturserver.de", "Mittwald", HintNone, OAuthProviderNone},
		{"Host Europe", "mx0.webpack.hosteurope.de.", "imap.hosteurope.de", "Host Europe", HintNone, OAuthProviderNone},
		{"ALL-INKL derived", "w0123456.kasserver.com.", "w0123456.kasserver.com", "ALL-INKL", HintAllInklUsername, OAuthProviderNone},
		{"netcup derived", "mx2f01.netcup.net.", "mx2f01.netcup.net", "netcup", HintNone, OAuthProviderNone},
		{"Google Workspace", "aspmx.l.google.com.", "imap.gmail.com", "Google Workspace / Gmail", HintNone, OAuthProviderGmail},
		{"Microsoft 365", "example-com.mail.protection.outlook.com.", "outlook.office365.com", "Microsoft 365 / Outlook", HintNone, OAuthProviderOutlook},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dns := &stubDNS{
				mx: map[string][]*net.MX{
					"acme.test": {{Host: tc.mxHost, Pref: 10}},
				},
			}
			svc := NewService(WithDNSResolver(dns), WithHostValidator(allowAllHosts), WithHTTPClientFactory(noHTTP))
			res, err := svc.Discover(context.Background(), "acme.test")
			if err != nil {
				t.Fatalf("Discover error: %v", err)
			}
			if !res.Found || res.Source != SourceMX || res.Host != tc.wantHost || res.Port != 993 || res.TLSMode != TLSModeImplicit || res.ProviderName != tc.wantProv || res.HintKey != tc.wantHint || res.RecommendedOAuthProvider != tc.wantOAuth {
				t.Fatalf("got %+v", res)
			}
		})
	}

	t.Run("rejects MX target failing SSRF validation", func(t *testing.T) {
		dns := &stubDNS{
			mx: map[string][]*net.MX{
				"blocked.test": {{Host: "w0123456.kasserver.com.", Pref: 10}},
			},
		}
		svc := NewService(WithDNSResolver(dns), WithHostValidator(blockHost("w0123456.kasserver.com")), WithHTTPClientFactory(noHTTP))
		res, err := svc.Discover(context.Background(), "blocked.test")
		if err != nil {
			t.Fatalf("Discover error: %v", err)
		}
		if res.Found {
			t.Fatalf("expected blocked MX target to be rejected, got %+v", res)
		}
	})
}

// rewriteTransport redirects HTTPS requests in tests to a local httptest.NewTLSServer
// while preserving the original Host header and path so we test real URL selection and TLS.
type rewriteTransport struct {
	target    *url.URL
	base      http.RoundTripper
	seenHosts []string
	seenPaths []string
}

func (rt *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.seenHosts = append(rt.seenHosts, req.URL.Host)
	rt.seenPaths = append(rt.seenPaths, req.URL.Path)
	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = rt.target.Scheme
	cloned.URL.Host = rt.target.Host
	return rt.base.RoundTrip(cloned)
}

func newTestTLSClientFactory(ts *httptest.Server) (HTTPClientFactory, *rewriteTransport) {
	targetURL, _ := url.Parse(ts.URL)
	rt := &rewriteTransport{
		target: targetURL,
		base:   ts.Client().Transport,
	}
	factory := func(_ context.Context, _ string) (*http.Client, error) {
		return &http.Client{
			Transport: rt,
			Timeout:   2 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}, nil
	}
	return factory, rt
}

func TestDiscoverStep4AutoconfigXMLAndGuardrails(t *testing.T) {
	t.Run("prefers SSL over STARTTLS and ignores plain", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mail/config-v1.1.xml" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(`<?xml version="1.0"?>
<clientConfig version="1.1">
  <emailProvider id="selfhosted.test">
    <incomingServer type="imap">
      <hostname>plain.selfhosted.test</hostname>
      <port>143</port>
      <socketType>plain</socketType>
    </incomingServer>
    <incomingServer type="imap">
      <hostname>starttls.selfhosted.test</hostname>
      <port>143</port>
      <socketType>STARTTLS</socketType>
    </incomingServer>
    <incomingServer type="imap">
      <hostname>ssl.selfhosted.test</hostname>
      <port>993</port>
      <socketType>SSL</socketType>
    </incomingServer>
  </emailProvider>
</clientConfig>`))
		}))
		defer ts.Close()

		factory, rt := newTestTLSClientFactory(ts)
		svc := NewService(WithDNSResolver(&stubDNS{}), WithHostValidator(allowAllHosts), WithHTTPClientFactory(factory))
		res, err := svc.Discover(context.Background(), "selfhosted.test")
		if err != nil {
			t.Fatalf("Discover error: %v", err)
		}
		if !res.Found || res.Source != SourceAutoconfig || res.Host != "ssl.selfhosted.test" || res.Port != 993 || res.TLSMode != TLSModeImplicit {
			t.Fatalf("got %+v", res)
		}
		if len(rt.seenHosts) != 1 || rt.seenHosts[0] != "autoconfig.selfhosted.test" {
			t.Fatalf("expected autoconfig.<domain> first, got %v", rt.seenHosts)
		}
	})

	t.Run("falls back to .well-known/autoconfig when autoconfig subdomain misses", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/.well-known/autoconfig/mail/config-v1.1.xml" {
				_, _ = w.Write([]byte(`<clientConfig version="1.1"><emailProvider><incomingServer type="imap"><hostname>mail.wellknown.test</hostname><port>143</port><socketType>STARTTLS</socketType></incomingServer></emailProvider></clientConfig>`))
				return
			}
			http.NotFound(w, r)
		}))
		defer ts.Close()

		factory, rt := newTestTLSClientFactory(ts)
		svc := NewService(WithDNSResolver(&stubDNS{}), WithHostValidator(allowAllHosts), WithHTTPClientFactory(factory))
		res, err := svc.Discover(context.Background(), "wellknown.test")
		if err != nil {
			t.Fatalf("Discover error: %v", err)
		}
		if !res.Found || res.Source != SourceAutoconfig || res.Host != "mail.wellknown.test" || res.Port != 143 || res.TLSMode != TLSModeStartTLS {
			t.Fatalf("got %+v", res)
		}
		if len(rt.seenPaths) != 2 || rt.seenPaths[1] != "/.well-known/autoconfig/mail/config-v1.1.xml" {
			t.Fatalf("expected fallback to .well-known, saw %v", rt.seenPaths)
		}
	})

	t.Run("rejects plain-only XML", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`<clientConfig version="1.1"><emailProvider><incomingServer type="imap"><hostname>plain.example.test</hostname><port>143</port><socketType>plain</socketType></incomingServer></emailProvider></clientConfig>`))
		}))
		defer ts.Close()

		factory, _ := newTestTLSClientFactory(ts)
		svc := NewService(WithDNSResolver(&stubDNS{}), WithHostValidator(allowAllHosts), WithHTTPClientFactory(factory))
		res, err := svc.Discover(context.Background(), "plainonly.test")
		if err != nil || res.Found {
			t.Fatalf("expected plain-only XML to return found:false, got (%+v, %v)", res, err)
		}
	})

	t.Run("rejects redirects", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://other.example.test/mail/config-v1.1.xml", http.StatusFound)
		}))
		defer ts.Close()

		factory, _ := newTestTLSClientFactory(ts)
		svc := NewService(WithDNSResolver(&stubDNS{}), WithHostValidator(allowAllHosts), WithHTTPClientFactory(factory))
		res, err := svc.Discover(context.Background(), "redirect.test")
		if err != nil || res.Found {
			t.Fatalf("expected redirect to return found:false, got (%+v, %v)", res, err)
		}
	})

	t.Run("rejects oversized XML responses (> 64 KiB)", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			padding := strings.Repeat(" ", maxAutoconfigBytes+100)
			_, _ = w.Write([]byte(`<clientConfig version="1.1"><emailProvider><incomingServer type="imap"><hostname>big.example.test</hostname><port>993</port><socketType>SSL</socketType></incomingServer></emailProvider>` + padding + `</clientConfig>`))
		}))
		defer ts.Close()

		factory, _ := newTestTLSClientFactory(ts)
		svc := NewService(WithDNSResolver(&stubDNS{}), WithHostValidator(allowAllHosts), WithHTTPClientFactory(factory))
		res, err := svc.Discover(context.Background(), "oversized.test")
		if err != nil || res.Found {
			t.Fatalf("expected oversized response to return found:false, got (%+v, %v)", res, err)
		}
	})

	t.Run("rejects untrusted TLS certificate", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`<clientConfig version="1.1"><emailProvider><incomingServer type="imap"><hostname>mail.badcert.test</hostname><port>993</port><socketType>SSL</socketType></incomingServer></emailProvider></clientConfig>`))
		}))
		defer ts.Close()

		targetURL, _ := url.Parse(ts.URL)
		// Use http.DefaultTransport which does NOT trust httptest's self-signed cert.
		rt := &rewriteTransport{target: targetURL, base: http.DefaultTransport}
		factory := func(_ context.Context, _ string) (*http.Client, error) {
			return &http.Client{Transport: rt, Timeout: 2 * time.Second}, nil
		}
		svc := NewService(WithDNSResolver(&stubDNS{}), WithHostValidator(allowAllHosts), WithHTTPClientFactory(factory))
		res, err := svc.Discover(context.Background(), "badcert.test")
		if err != nil || res.Found {
			t.Fatalf("expected untrusted TLS cert to return found:false, got (%+v, %v)", res, err)
		}
	})

	t.Run("rejects SSRF-blocked IMAP target host in XML", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`<clientConfig version="1.1"><emailProvider><incomingServer type="imap"><hostname>blocked.internal</hostname><port>993</port><socketType>SSL</socketType></incomingServer></emailProvider></clientConfig>`))
		}))
		defer ts.Close()

		factory, _ := newTestTLSClientFactory(ts)
		svc := NewService(WithDNSResolver(&stubDNS{}), WithHostValidator(blockHost("blocked.internal")), WithHTTPClientFactory(factory))
		res, err := svc.Discover(context.Background(), "ssrfxml.test")
		if err != nil || res.Found {
			t.Fatalf("expected SSRF-blocked XML target to return found:false, got (%+v, %v)", res, err)
		}
	})

	t.Run("handles timeout gracefully with found:false", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(500 * time.Millisecond):
			}
		}))
		defer ts.Close()

		factory, _ := newTestTLSClientFactory(ts)
		svc := NewService(
			WithDNSResolver(&stubDNS{}),
			WithHostValidator(allowAllHosts),
			WithHTTPClientFactory(factory),
			WithTimeout(50*time.Millisecond),
		)
		res, err := svc.Discover(context.Background(), "slow.test")
		if err != nil || res.Found {
			t.Fatalf("expected timeout to return found:false, got (%+v, %v)", res, err)
		}
	})

	t.Run("propagates discovery timeout context to HTTPClientFactory pre-dial validation", func(t *testing.T) {
		var sawDeadline bool
		svc := NewService(
			WithDNSResolver(&stubDNS{}),
			WithHostValidator(allowAllHosts),
			WithTimeout(100*time.Millisecond),
			WithHTTPClientFactory(func(ctx context.Context, _ string) (*http.Client, error) {
				_, sawDeadline = ctx.Deadline()
				return nil, errors.New("stop")
			}),
		)
		res, err := svc.Discover(context.Background(), "deadline.test")
		if err != nil || res.Found {
			t.Fatalf("unexpected result (%+v, %v)", res, err)
		}
		if !sawDeadline {
			t.Fatal("expected discovery context deadline to be propagated to HTTPClientFactory")
		}
	})
}
