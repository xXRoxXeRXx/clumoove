package maildiscovery

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"backend/internal/storage"
)

const (
	defaultDiscoveryTimeout = 4 * time.Second
	maxAutoconfigBytes      = 64 << 10 // 64 KiB
)

// ErrInvalidDomain is returned when the caller supplies a malformed domain,
// a full email address, a URL, or a literal IP address.
var ErrInvalidDomain = errors.New("invalid mail domain")

// DNSResolver is the outermost DNS boundary used by the discovery service.
type DNSResolver interface {
	LookupSRV(ctx context.Context, service, proto, name string) (cname string, addrs []*net.SRV, err error)
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
}

// HostValidator validates that a discovered IMAP target host is permitted by the SSRF egress policy.
type HostValidator func(ctx context.Context, host string) error

// HTTPClientFactory constructs an SSRF-protected HTTP client for a specific HTTPS autoconfig URL.
type HTTPClientFactory func(ctx context.Context, rawURL string) (*http.Client, error)

// Result is the structured outcome of IMAP autodiscover for a normalized domain.
type Result struct {
	Found                    bool            `json:"found"`
	Source                   DiscoverySource `json:"source,omitempty"`
	ProviderName             string          `json:"provider_name,omitempty"`
	Host                     string          `json:"host,omitempty"`
	Port                     int             `json:"port,omitempty"`
	TLSMode                  TLSMode         `json:"tls_mode,omitempty"`
	HintKey                  HintKey         `json:"hint_key,omitempty"`
	RecommendedOAuthProvider OAuthProvider   `json:"recommended_oauth_provider,omitempty"`
}

// Service resolves IMAP settings for a domain via a strict four-step chain:
//  1. Local curated domain map (zero network latency)
//  2. DNS SRV records (RFC 6186: _imaps._tcp preferred over _imap._tcp)
//  3. DNS MX heuristics (German webhosters + Google Workspace / Microsoft 365)
//  4. HTTPS-only Thunderbird Autoconfig XML
type Service struct {
	dns           DNSResolver
	validateHost  HostValidator
	newHTTPClient HTTPClientFactory
	timeout       time.Duration
}

// Option configures outer dependencies on a Service (primarily for tests).
type Option func(*Service)

// WithDNSResolver injects a custom DNS resolver.
func WithDNSResolver(r DNSResolver) Option {
	return func(s *Service) {
		if r != nil {
			s.dns = r
		}
	}
}

// WithHostValidator injects a custom SSRF egress host validator.
func WithHostValidator(fn HostValidator) Option {
	return func(s *Service) {
		if fn != nil {
			s.validateHost = fn
		}
	}
}

// WithHTTPClientFactory injects a custom HTTPS client factory for Autoconfig fetches.
func WithHTTPClientFactory(fn HTTPClientFactory) Option {
	return func(s *Service) {
		if fn != nil {
			s.newHTTPClient = fn
		}
	}
}

// WithTimeout overrides the total discovery timeout.
func WithTimeout(d time.Duration) Option {
	return func(s *Service) {
		if d > 0 {
			s.timeout = d
		}
	}
}

// NewService constructs a mail discovery Service with production SSRF defaults.
func NewService(opts ...Option) *Service {
	svc := &Service{
		dns:           net.DefaultResolver,
		validateHost:  storage.ValidateEgressHostContext,
		newHTTPClient: storage.NewEgressHTTPClientContext,
		timeout:       defaultDiscoveryTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	return svc
}

// ValidateDomain strictly validates and normalizes a bare DNS domain name.
// It rejects email addresses (containing @), URL schemes, paths, ports,
// whitespace, IP literals, and syntactically invalid hostnames.
func ValidateDomain(raw string) (string, error) {
	if raw == "" || len(raw) > 253 {
		return "", ErrInvalidDomain
	}
	if strings.ContainsAny(raw, " \t\r\n@/\\:?#") {
		return "", ErrInvalidDomain
	}
	domain := strings.ToLower(raw)
	if !isValidHostname(domain) {
		return "", ErrInvalidDomain
	}
	return domain, nil
}

// isValidHostname validates a multi-label DNS hostname (rejecting IP literals and invalid labels).
func isValidHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if net.ParseIP(host) != nil {
		return false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if !isAlphaNum(label[0]) || !isAlphaNum(label[len(label)-1]) {
			return false
		}
		for i := 1; i < len(label)-1; i++ {
			c := label[i]
			if !isAlphaNum(c) && c != '-' {
				return false
			}
		}
	}
	// TLD must contain at least one ASCII letter (rules out numeric IPv4 forms).
	tld := labels[len(labels)-1]
	hasLetter := false
	for i := 0; i < len(tld); i++ {
		if tld[i] >= 'a' && tld[i] <= 'z' {
			hasLetter = true
			break
		}
	}
	return hasLetter
}

func isAlphaNum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func isValidPort(port int) bool {
	return port >= 1 && port <= 65535
}

// Discover resolves IMAP settings for rawDomain using the four-step chain.
// Returns ErrInvalidDomain only when rawDomain fails input validation; all
// lookup misses, timeouts, or blocked targets return Result{Found: false}, nil.
func (s *Service) Discover(ctx context.Context, rawDomain string) (Result, error) {
	domain, err := ValidateDomain(rawDomain)
	if err != nil {
		return Result{}, err
	}

	// Step 1: Local curated domain map (zero network latency).
	if entry, ok := domainIndex[domain]; ok {
		return Result{
			Found:                    true,
			Source:                   SourcePreset,
			ProviderName:             entry.Name,
			Host:                     entry.Host,
			Port:                     entry.Port,
			TLSMode:                  entry.TLSMode,
			HintKey:                  entry.HintKey,
			RecommendedOAuthProvider: entry.RecommendedOAuthProvider,
		}, nil
	}

	discoverCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	// Step 2: DNS SRV records (RFC 6186).
	if res, ok := s.discoverViaSRV(discoverCtx, domain); ok {
		return res, nil
	}

	// Step 3: DNS MX heuristics.
	if res, ok := s.discoverViaMX(discoverCtx, domain); ok {
		return res, nil
	}

	// Step 4: HTTPS-only Thunderbird Autoconfig XML.
	if res, ok := s.discoverViaAutoconfig(discoverCtx, domain); ok {
		return res, nil
	}

	return Result{Found: false}, nil
}

func (s *Service) discoverViaSRV(ctx context.Context, domain string) (Result, bool) {
	type srvProbe struct {
		service string
		tlsMode TLSMode
	}
	probes := []srvProbe{
		{service: "imaps", tlsMode: TLSModeImplicit},
		{service: "imap", tlsMode: TLSModeStartTLS},
	}

	for _, probe := range probes {
		if ctx.Err() != nil {
			return Result{}, false
		}
		_, records, err := s.dns.LookupSRV(ctx, probe.service, "tcp", domain)
		if err != nil || len(records) == 0 {
			continue
		}
		ordered := make([]*net.SRV, len(records))
		copy(ordered, records)
		sort.SliceStable(ordered, func(i, j int) bool {
			if ordered[i].Priority != ordered[j].Priority {
				return ordered[i].Priority < ordered[j].Priority
			}
			return ordered[i].Weight > ordered[j].Weight
		})
		for _, rec := range ordered {
			if rec == nil {
				continue
			}
			rawTarget := strings.TrimSpace(rec.Target)
			if rawTarget == "" || rawTarget == "." {
				// RFC 6186: "." explicitly declares the service unavailable.
				continue
			}
			host := strings.ToLower(strings.TrimSuffix(rawTarget, "."))
			port := int(rec.Port)
			if !isValidHostname(host) || !isValidPort(port) {
				continue
			}
			if err := s.validateHost(ctx, host); err != nil {
				continue
			}
			return Result{
				Found:   true,
				Source:  SourceSRV,
				Host:    host,
				Port:    port,
				TLSMode: probe.tlsMode,
			}, true
		}
	}
	return Result{}, false
}

func (s *Service) discoverViaMX(ctx context.Context, domain string) (Result, bool) {
	if ctx.Err() != nil {
		return Result{}, false
	}
	records, err := s.dns.LookupMX(ctx, domain)
	if err != nil || len(records) == 0 {
		return Result{}, false
	}
	ordered := make([]*net.MX, len(records))
	copy(ordered, records)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].Pref < ordered[j].Pref
	})

	for _, rec := range ordered {
		if rec == nil {
			continue
		}
		mxHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rec.Host), "."))
		if mxHost == "" {
			continue
		}
		for _, entry := range curatedCatalog {
			if len(entry.MXSuffixes) == 0 {
				continue
			}
			matched := false
			for _, suffix := range entry.MXSuffixes {
				if matchHostSuffix(mxHost, suffix, entry.DeriveHostFromMX) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}

			targetHost := entry.Host
			if entry.DeriveHostFromMX {
				targetHost = mxHost
			}
			if !isValidHostname(targetHost) || !isValidPort(entry.Port) {
				continue
			}
			if err := s.validateHost(ctx, targetHost); err != nil {
				continue
			}
			return Result{
				Found:                    true,
				Source:                   SourceMX,
				ProviderName:             entry.Name,
				Host:                     targetHost,
				Port:                     entry.Port,
				TLSMode:                  entry.TLSMode,
				HintKey:                  entry.HintKey,
				RecommendedOAuthProvider: entry.RecommendedOAuthProvider,
			}, true
		}
	}
	return Result{}, false
}

type autoconfigClientConfig struct {
	EmailProvider struct {
		IncomingServers []autoconfigServer `xml:"incomingServer"`
	} `xml:"emailProvider"`
}

type autoconfigServer struct {
	Type       string `xml:"type,attr"`
	Hostname   string `xml:"hostname"`
	Port       string `xml:"port"`
	SocketType string `xml:"socketType"`
}

func (s *Service) discoverViaAutoconfig(ctx context.Context, domain string) (Result, bool) {
	candidates := []string{
		fmt.Sprintf("https://autoconfig.%s/mail/config-v1.1.xml", domain),
		fmt.Sprintf("https://%s/.well-known/autoconfig/mail/config-v1.1.xml", domain),
	}

	for _, rawURL := range candidates {
		if ctx.Err() != nil {
			return Result{}, false
		}
		body, ok := s.fetchAutoconfigXML(ctx, rawURL)
		if !ok {
			continue
		}
		if res, found := s.parseAutoconfigXML(ctx, body); found {
			return res, true
		}
	}
	return Result{}, false
}

func (s *Service) fetchAutoconfigXML(ctx context.Context, rawURL string) ([]byte, bool) {
	parsed, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Hostname() == "" {
		return nil, false
	}
	client, err := s.newHTTPClient(ctx, rawURL)
	if err != nil || client == nil {
		return nil, false
	}
	// Ensure redirects are never followed even if a custom test client omitted CheckRedirect.
	if client.CheckRedirect == nil {
		cloned := *client
		cloned.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		}
		client = &cloned
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Accept", "application/xml, text/xml")

	resp, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()

	// Strictly require 200 OK (rejects 3xx redirects, 4xx, 5xx).
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAutoconfigBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxAutoconfigBytes {
		return nil, false
	}
	return data, true
}

func (s *Service) parseAutoconfigXML(ctx context.Context, data []byte) (Result, bool) {
	var cfg autoconfigClientConfig
	if err := xml.Unmarshal(data, &cfg); err != nil {
		return Result{}, false
	}

	var starttlsCandidate *Result
	for _, srv := range cfg.EmailProvider.IncomingServers {
		if !strings.EqualFold(strings.TrimSpace(srv.Type), "imap") {
			continue
		}
		var tlsMode TLSMode
		switch strings.ToUpper(strings.TrimSpace(srv.SocketType)) {
		case "SSL":
			tlsMode = TLSModeImplicit
		case "STARTTLS":
			tlsMode = TLSModeStartTLS
		default:
			// Strictly ignore "plain" or unknown socket types.
			continue
		}

		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(srv.Hostname), "."))
		port, err := strconv.Atoi(strings.TrimSpace(srv.Port))
		if err != nil || !isValidHostname(host) || !isValidPort(port) {
			continue
		}
		if err := s.validateHost(ctx, host); err != nil {
			continue
		}

		res := Result{
			Found:   true,
			Source:  SourceAutoconfig,
			Host:    host,
			Port:    port,
			TLSMode: tlsMode,
		}
		if tlsMode == TLSModeImplicit {
			return res, true
		}
		if starttlsCandidate == nil {
			copyRes := res
			starttlsCandidate = &copyRes
		}
	}

	if starttlsCandidate != nil {
		return *starttlsCandidate, true
	}
	return Result{}, false
}
