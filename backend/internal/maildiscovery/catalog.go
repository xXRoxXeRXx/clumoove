package maildiscovery

import "strings"

// TLSMode represents the IMAP transport security mode returned by presets and autodiscover.
type TLSMode string

const (
	TLSModeImplicit TLSMode = "implicit"
	TLSModeStartTLS TLSMode = "starttls"
)

// DiscoverySource identifies which step of the resolution chain produced a match.
type DiscoverySource string

const (
	SourcePreset     DiscoverySource = "preset"
	SourceSRV        DiscoverySource = "srv"
	SourceMX         DiscoverySource = "mx"
	SourceAutoconfig DiscoverySource = "autoconfig"
)

// HintKey identifies localized provider-specific setup guidance in the frontend.
type HintKey string

const (
	HintNone                 HintKey = ""
	HintTOnlineEmailPassword HintKey = "t_online_email_password"
	HintGMXWebDEIMAPEnable   HintKey = "gmx_webde_imap_enable"
	HintAppPasswordRequired  HintKey = "app_password_required"
	HintAllInklUsername      HintKey = "all_inkl_username"
)

// OAuthProvider identifies a recommended OAuth provider for a detected mail domain.
type OAuthProvider string

const (
	OAuthProviderNone    OAuthProvider = ""
	OAuthProviderGmail   OAuthProvider = "gmail"
	OAuthProviderOutlook OAuthProvider = "outlook"
)

// Preset is the public representation of a selectable manual IMAP provider preset.
type Preset struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Host    string  `json:"host"`
	Port    int     `json:"port"`
	TLSMode TLSMode `json:"tls_mode"`
	HintKey HintKey `json:"hint_key,omitempty"`
}

// providerEntry is the single-source-of-truth definition for a curated mail provider
// or webhoster in the backend catalog.
type providerEntry struct {
	ID                       string
	Name                     string
	Selectable               bool
	Host                     string
	Port                     int
	TLSMode                  TLSMode
	HintKey                  HintKey
	RecommendedOAuthProvider OAuthProvider
	Domains                  []string
	MXSuffixes               []string
	// DeriveHostFromMX uses the matched MX hostname directly as the IMAP server
	// hostname (for webhosters with account-specific hosts such as ALL-INKL and netcup).
	DeriveHostFromMX bool
}

// curatedCatalog is the ordered list of curated DACH, privacy-focused, German webhoster,
// and common international mail providers.
var curatedCatalog = []providerEntry{
	// DACH freemailers
	{
		ID:         "t-online",
		Name:       "T-Online",
		Selectable: true,
		Host:       "secureimap.t-online.de",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		HintKey:    HintTOnlineEmailPassword,
		Domains:    []string{"t-online.de", "magenta.de"},
	},
	{
		ID:         "gmx",
		Name:       "GMX",
		Selectable: true,
		Host:       "imap.gmx.net",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		HintKey:    HintGMXWebDEIMAPEnable,
		Domains:    []string{"gmx.de", "gmx.net", "gmx.at", "gmx.ch", "gmx.com", "gmx.eu", "gmx.org", "gmx.info", "gmx.biz"},
	},
	{
		ID:         "webde",
		Name:       "WEB.DE",
		Selectable: true,
		Host:       "imap.web.de",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		HintKey:    HintGMXWebDEIMAPEnable,
		Domains:    []string{"web.de", "email.de"},
	},
	{
		ID:         "freenet",
		Name:       "freenet.de",
		Selectable: true,
		Host:       "mx.freenet.de",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		Domains:    []string{"freenet.de"},
	},
	{
		ID:         "1und1",
		Name:       "1&1 Mail",
		Selectable: true,
		Host:       "imap.1und1.de",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		Domains:    []string{"1und1.de", "online.de", "onlinehome.de"},
	},
	{
		ID:         "vodafone",
		Name:       "Vodafone / Arcor",
		Selectable: true,
		Host:       "imap.vodafonemail.de",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		Domains:    []string{"vodafone.de", "vodafonemail.de", "arcor.de", "kabelmail.de"},
	},
	{
		ID:         "bluewin",
		Name:       "Bluewin",
		Selectable: true,
		Host:       "imaps.bluewin.ch",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		Domains:    []string{"bluewin.ch", "bluemail.ch"},
	},

	// German privacy-focused mail providers
	{
		ID:         "mailbox_org",
		Name:       "mailbox.org",
		Selectable: true,
		Host:       "imap.mailbox.org",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		Domains:    []string{"mailbox.org"},
		MXSuffixes: []string{"mailbox.org"},
	},
	{
		ID:         "posteo",
		Name:       "Posteo",
		Selectable: true,
		Host:       "posteo.de",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		Domains:    []string{"posteo.de", "posteo.net", "posteo.org", "posteo.at", "posteo.ch", "posteo.eu", "posteo.me", "posteo.co"},
	},

	// German webhosters with fixed unified IMAP hosts
	{
		ID:         "ionos",
		Name:       "IONOS",
		Selectable: true,
		Host:       "imap.ionos.de",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		MXSuffixes: []string{"kundenserver.de", "ionos.de", "ionos.com"},
	},
	{
		ID:         "strato",
		Name:       "STRATO",
		Selectable: true,
		Host:       "imap.strato.de",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		MXSuffixes: []string{"rzone.de", "strato.de"},
	},
	{
		ID:         "hetzner",
		Name:       "Hetzner",
		Selectable: true,
		Host:       "mail.your-server.de",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		MXSuffixes: []string{"your-server.de"},
	},
	{
		ID:         "domainfactory",
		Name:       "DomainFactory",
		Selectable: true,
		Host:       "sslmailpool.ispgateway.de",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		MXSuffixes: []string{"ispgateway.de"},
	},
	{
		ID:         "mittwald",
		Name:       "Mittwald",
		Selectable: true,
		Host:       "mail.agenturserver.de",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		MXSuffixes: []string{"agenturserver.de"},
	},

	// Common international IMAP providers
	{
		ID:         "icloud",
		Name:       "iCloud Mail",
		Selectable: true,
		Host:       "imap.mail.me.com",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		HintKey:    HintAppPasswordRequired,
		Domains:    []string{"icloud.com", "me.com", "mac.com"},
	},
	{
		ID:         "yahoo",
		Name:       "Yahoo",
		Selectable: true,
		Host:       "imap.mail.yahoo.com",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		HintKey:    HintAppPasswordRequired,
		Domains:    []string{"yahoo.com", "yahoo.de", "yahoo.at", "yahoo.ch", "ymail.com", "rocketmail.com"},
	},

	// MX-only / custom-host webhosters (excluded from manual preset dropdown)
	{
		ID:               "all_inkl",
		Name:             "ALL-INKL",
		Selectable:       false,
		Port:             993,
		TLSMode:          TLSModeImplicit,
		HintKey:          HintAllInklUsername,
		MXSuffixes:       []string{"kasserver.com"},
		DeriveHostFromMX: true,
	},
	{
		ID:               "netcup",
		Name:             "netcup",
		Selectable:       false,
		Port:             993,
		TLSMode:          TLSModeImplicit,
		MXSuffixes:       []string{"netcup.net"},
		DeriveHostFromMX: true,
	},
	{
		ID:         "hosteurope",
		Name:       "Host Europe",
		Selectable: false,
		Host:       "imap.hosteurope.de",
		Port:       993,
		TLSMode:    TLSModeImplicit,
		MXSuffixes: []string{"hosteurope.de", "server-he.de"},
	},

	// OAuth-backed mail suites (excluded from manual IMAP preset dropdown)
	{
		ID:                       "google_workspace",
		Name:                     "Google Workspace / Gmail",
		Selectable:               false,
		Host:                     "imap.gmail.com",
		Port:                     993,
		TLSMode:                  TLSModeImplicit,
		RecommendedOAuthProvider: OAuthProviderGmail,
		Domains:                  []string{"gmail.com", "googlemail.com"},
		MXSuffixes:               []string{"google.com", "googlemail.com"},
	},
	{
		ID:                       "microsoft_365",
		Name:                     "Microsoft 365 / Outlook",
		Selectable:               false,
		Host:                     "outlook.office365.com",
		Port:                     993,
		TLSMode:                  TLSModeImplicit,
		RecommendedOAuthProvider: OAuthProviderOutlook,
		Domains:                  []string{"outlook.com", "outlook.de", "hotmail.com", "hotmail.de", "live.com", "live.de", "msn.com"},
		MXSuffixes:               []string{"mail.protection.outlook.com", "olc.protection.outlook.com"},
	},
}

var domainIndex = buildDomainIndex(curatedCatalog)

func buildDomainIndex(entries []providerEntry) map[string]providerEntry {
	index := make(map[string]providerEntry, len(entries)*2)
	for _, entry := range entries {
		for _, domain := range entry.Domains {
			index[strings.ToLower(domain)] = entry
		}
	}
	return index
}

// SelectablePresets returns the ordered list of curated providers that have a
// directly usable fixed IMAP hostname.
func SelectablePresets() []Preset {
	presets := make([]Preset, 0, len(curatedCatalog))
	for _, entry := range curatedCatalog {
		if !entry.Selectable {
			continue
		}
		presets = append(presets, Preset{
			ID:      entry.ID,
			Name:    entry.Name,
			Host:    entry.Host,
			Port:    entry.Port,
			TLSMode: entry.TLSMode,
			HintKey: entry.HintKey,
		})
	}
	return presets
}

// matchHostSuffix reports whether host equals suffix or is a strict subdomain of suffix.
func matchHostSuffix(host, suffix string, requireSubdomain bool) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	suffix = strings.ToLower(strings.TrimSuffix(suffix, "."))
	if host == "" || suffix == "" {
		return false
	}
	if strings.HasSuffix(host, "."+suffix) {
		return true
	}
	return !requireSubdomain && host == suffix
}
