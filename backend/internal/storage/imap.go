package storage

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
)

const (
	imapConnectTimeout = 30 * time.Second

	// GmailIMAPHost and GmailIMAPPort are the fixed IMAP endpoint for Gmail.
	GmailIMAPHost = "imap.gmail.com"
	GmailIMAPPort = "993"

	// OutlookIMAPHost is Microsoft's fixed IMAP endpoint for Microsoft 365 and
	// Outlook.com mailboxes.
	OutlookIMAPHost = "outlook.office365.com"
	// OutlookIMAPPort is the implicit TLS IMAP port for OutlookIMAPHost.
	OutlookIMAPPort = "993"
)

// Typed sentinel errors for IMAP connection diagnostics. None of these ever
// embed email addresses, subjects, passwords, or raw server text.
var (
	// ErrIMAPAuth reports rejected IMAP credentials. It wraps ErrAuth.
	ErrIMAPAuth = fmt.Errorf("imap authentication failed: %w", ErrAuth)
	// ErrIMAPDisabled reports that the mail server explicitly refused access
	// because IMAP is disabled for the account.
	ErrIMAPDisabled = errors.New("imap access is disabled")
	// ErrTLSCertificate reports an invalid, untrusted, or mismatched TLS
	// certificate, or a server that refuses required TLS/STARTTLS negotiation.
	ErrTLSCertificate = errors.New("tls certificate validation failed")
	// ErrServerUnreachable reports a network-level failure reaching the mail
	// server (DNS error, connection refused, timeout, or premature disconnect).
	ErrServerUnreachable = errors.New("mail server unreachable")
)

type imapTLSMode int

const (
	imapImplicitTLS imapTLSMode = iota
	imapStartTLS
)

type imapAuthMode int

const (
	imapAuthPassword imapAuthMode = iota
	imapAuthXOAUTH2
)

// xoauth2Client implements the SASL XOAUTH2 mechanism for IMAP OAuth2 sign-in.
type xoauth2Client struct {
	username    string
	accessToken string
}

func newXOAUTH2Client(username, accessToken string) sasl.Client {
	return &xoauth2Client{username: username, accessToken: accessToken}
}

func (c *xoauth2Client) Start() (mech string, ir []byte, err error) {
	ir = []byte("user=" + c.username + "\x01auth=Bearer " + c.accessToken + "\x01\x01")
	return "XOAUTH2", ir, nil
}

func (c *xoauth2Client) Next(_ []byte) ([]byte, error) {
	// Per XOAUTH2 protocol, respond to an error challenge with an empty line so
	// the server finishes with a tagged NO response.
	return []byte{}, nil
}

// IMAPProvider connects to an IMAP mailbox over implicit TLS (imaps://) or
// enforced STARTTLS (imap://...?tls=starttls). Plaintext connections and
// unverified certificates are never permitted.
type IMAPProvider struct {
	catalogueTraits
	providerType   string
	Host           string
	Port           string
	Username       string
	Password       string
	mode           imapTLSMode
	authMode       imapAuthMode
	tokenRefresher func(ctx context.Context, force bool) (string, error)
	tlsConfig      *tls.Config

	// dialContext defaults to egressDialer(Host) in production and may be
	// overridden in package tests to reach an in-process imaptest.Server.
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)

	mu        sync.Mutex
	client    *imapclient.Client
	conn      net.Conn
	gmailExt  *imapGmailExtSession
	delimiter rune
}

var (
	_ StorageProvider  = (*IMAPProvider)(nil)
	_ MailSource       = (*IMAPProvider)(nil)
	_ MailTarget       = (*IMAPProvider)(nil)
	_ MailLabelTarget  = (*IMAPProvider)(nil)
	_ MailFolderLister = (*IMAPProvider)(nil)
)

// ValidateIMAPConnectionURL validates an IMAP connection URL before saving or
// dialing. Only implicit TLS (imaps://host[:port]) and enforced STARTTLS
// (imap://host[:port]?tls=starttls) are accepted.
func ValidateIMAPConnectionURL(rawURL string) error {
	_, _, _, err := parseIMAPURL(rawURL)
	return err
}

func parseIMAPURL(rawURL string) (string, string, imapTLSMode, error) {
	u, err := url.Parse(rawURL)
	if err != nil || !u.IsAbs() || u.Hostname() == "" {
		return "", "", 0, errors.New("invalid IMAP URL")
	}
	if u.User != nil {
		return "", "", 0, ErrURLContainsCredentials
	}
	if u.Fragment != "" || u.Path != "" || u.RawPath != "" || u.ForceQuery {
		return "", "", 0, errors.New("IMAP URL must not contain a path or fragment")
	}
	port := u.Port()
	if port != "" {
		value, parseErr := strconv.Atoi(port)
		if parseErr != nil || value < 1 || value > 65535 {
			return "", "", 0, errors.New("invalid IMAP port")
		}
	}
	query := u.Query()
	if len(query) > 1 {
		return "", "", 0, errors.New("invalid IMAP URL parameters")
	}

	switch u.Scheme {
	case "imaps":
		if len(query) != 0 {
			return "", "", 0, errors.New("implicit IMAPS URL must not contain parameters")
		}
		if port == "" {
			port = "993"
		}
		return u.Hostname(), port, imapImplicitTLS, nil
	case "imap":
		values, ok := query["tls"]
		if !ok || len(values) != 1 || values[0] != "starttls" {
			return "", "", 0, errors.New("IMAP URL must specify tls=starttls")
		}
		if port == "" {
			port = "143"
		}
		return u.Hostname(), port, imapStartTLS, nil
	default:
		return "", "", 0, errors.New("IMAP URL must use imaps or imap scheme")
	}
}

// ValidateGmailConnectionURL validates a Gmail connection URL. Gmail always
// connects to the fixed host imap.gmail.com:993 over implicit TLS; only OAuth
// ("oauth://gmail") or the fixed app-password endpoint
// ("imaps://imap.gmail.com[:993]") are accepted.
func ValidateGmailConnectionURL(rawURL string) error {
	_, err := parseGmailAuthMode(rawURL)
	return err
}

func parseGmailAuthMode(rawURL string) (imapAuthMode, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return 0, errors.New("Gmail URL must be oauth://gmail or imaps://imap.gmail.com:993")
	}
	if strings.EqualFold(trimmed, "oauth://gmail") {
		return imapAuthXOAUTH2, nil
	}
	host, port, mode, err := parseIMAPURL(trimmed)
	if err != nil {
		return 0, err
	}
	if !strings.EqualFold(host, GmailIMAPHost) || port != GmailIMAPPort || mode != imapImplicitTLS {
		return 0, errors.New("Gmail must use fixed host imap.gmail.com:993 over implicit TLS")
	}
	return imapAuthPassword, nil
}

// NewGmailProvider constructs an IMAPProvider pinned to imap.gmail.com:993 over
// implicit TLS. OAuth connections (oauth://gmail) authenticate with SASL
// XOAUTH2; app-password connections authenticate with LOGIN.
func NewGmailProvider(rawURL, username, password string, tokenRefresher func(ctx context.Context, force bool) (string, error)) (*IMAPProvider, error) {
	authMode, err := parseGmailAuthMode(rawURL)
	if err != nil {
		return nil, err
	}
	return &IMAPProvider{
		providerType:   "gmail",
		Host:           GmailIMAPHost,
		Port:           GmailIMAPPort,
		Username:       username,
		Password:       password,
		mode:           imapImplicitTLS,
		authMode:       authMode,
		tokenRefresher: tokenRefresher,
		tlsConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: GmailIMAPHost,
		},
	}, nil
}

// NewIMAPProvider constructs an IMAPProvider after validating the URL and
// running SSRF egress checks on the host.
func NewIMAPProvider(ctx context.Context, rawURL, username, password string) (*IMAPProvider, error) {
	host, port, mode, err := parseIMAPURL(rawURL)
	if err != nil {
		return nil, err
	}
	if err := validateEgressHostContext(ctx, host); err != nil {
		return nil, err
	}
	return &IMAPProvider{
		providerType: "imap",
		Host:         host,
		Port:         port,
		Username:     username,
		Password:     password,
		mode:         mode,
		authMode:     imapAuthPassword,
		tlsConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: host,
		},
	}, nil
}

// NewIMAPProviderWithTransport constructs an IMAPProvider using a caller-supplied
// dialer and trusted root CA pool (intended for in-process imaptest.Server tests).
// URL validation and strict TLS hostname/certificate verification remain enforced.
func NewIMAPProviderWithTransport(rawURL, username, password string, dialFn func(ctx context.Context, network, addr string) (net.Conn, error), rootCAs *x509.CertPool) (*IMAPProvider, error) {
	host, port, mode, err := parseIMAPURL(rawURL)
	if err != nil {
		return nil, err
	}
	return &IMAPProvider{
		Host:        host,
		Port:        port,
		Username:    username,
		Password:    password,
		mode:        mode,
		dialContext: dialFn,
		tlsConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: host,
			RootCAs:    rootCAs,
		},
	}, nil
}

// NewOutlookIMAPProvider constructs an OAuth2-only IMAPProvider pinned to
// Microsoft's fixed IMAP endpoint (outlook.office365.com:993, implicit TLS).
func NewOutlookIMAPProvider(username, accessToken string, refresher func(ctx context.Context, force bool) (string, error)) (*IMAPProvider, error) {
	if strings.TrimSpace(username) == "" {
		return nil, errors.New("outlook mailbox address is required")
	}
	if accessToken == "" && refresher == nil {
		return nil, errors.New("outlook OAuth access token is required")
	}
	return &IMAPProvider{
		Host:           OutlookIMAPHost,
		Port:           OutlookIMAPPort,
		Username:       strings.TrimSpace(username),
		Password:       accessToken,
		mode:           imapImplicitTLS,
		authMode:       imapAuthXOAUTH2,
		tokenRefresher: refresher,
		tlsConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: OutlookIMAPHost,
		},
	}, nil
}

func (p *IMAPProvider) dial(ctx context.Context) (net.Conn, error) {
	dialFn := p.dialContext
	if dialFn == nil {
		dialFn = egressDialer(p.Host)
	}
	return dialFn(ctx, "tcp", net.JoinHostPort(p.Host, p.Port))
}

func (p *IMAPProvider) effectiveTLSConfig() *tls.Config {
	if p.tlsConfig != nil {
		cfg := p.tlsConfig.Clone()
		cfg.InsecureSkipVerify = false
		if cfg.MinVersion < tls.VersionTLS12 {
			cfg.MinVersion = tls.VersionTLS12
		}
		if cfg.ServerName == "" {
			cfg.ServerName = p.Host
		}
		return cfg
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: p.Host,
	}
}

func (p *IMAPProvider) closeLocked() {
	if p.gmailExt != nil {
		p.gmailExt.close()
		p.gmailExt = nil
	}
	if p.client != nil {
		_ = p.client.Close()
		p.client = nil
	}
	if p.conn != nil {
		_ = p.conn.Close()
		p.conn = nil
	}
}

// Close closes any open IMAP connection.
func (p *IMAPProvider) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		_ = p.client.Logout().Wait()
	}
	p.closeLocked()
	return nil
}

// Connect establishes a TLS-verified IMAP session and authenticates with
// username and password or SASL XOAUTH2. Credentials are never sent before TLS
// is established.
func (p *IMAPProvider) Connect(ctx context.Context) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.connectLocked(ctx)
}

func (p *IMAPProvider) connectLocked(ctx context.Context) (bool, error) {
	return p.connectWithRetryLocked(ctx, false)
}

func (p *IMAPProvider) connectWithRetryLocked(ctx context.Context, refreshed bool) (bool, error) {
	if p.client != nil {
		if err := p.client.Noop().Wait(); err == nil {
			return true, nil
		}
		p.closeLocked()
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, imapConnectTimeout)
		defer cancel()
	}

	if p.authMode == imapAuthXOAUTH2 && p.Password == "" && p.tokenRefresher != nil {
		tok, err := p.tokenRefresher(ctx, false)
		if err != nil || tok == "" {
			return false, ErrIMAPAuth
		}
		p.Password = tok
	}

	rawConn, err := p.dial(ctx)
	if err != nil {
		return false, ErrServerUnreachable
	}

	// Abort blocking reads/handshakes if ctx is cancelled.
	stopCancel := context.AfterFunc(ctx, func() {
		_ = rawConn.Close()
	})
	defer stopCancel()

	tlsCfg := p.effectiveTLSConfig()
	var client *imapclient.Client

	switch p.mode {
	case imapImplicitTLS:
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return false, classifyIMAPTLSError(err)
		}
		p.conn = tlsConn
		client = imapclient.New(tlsConn, nil)
		if err := client.WaitGreeting(); err != nil {
			_ = client.Close()
			p.conn = nil
			return false, ErrServerUnreachable
		}

	case imapStartTLS:
		p.conn = rawConn
		var startErr error
		client, startErr = imapclient.NewStartTLS(rawConn, &imapclient.Options{
			TLSConfig: tlsCfg,
		})
		if startErr != nil {
			_ = rawConn.Close()
			p.conn = nil
			return false, classifyIMAPStartTLSError(startErr)
		}

	default:
		_ = rawConn.Close()
		return false, ErrTLSCertificate
	}

	p.client = client

	// Only authenticate after TLS has been established and verified.
	var authErr error
	if p.authMode == imapAuthXOAUTH2 {
		authErr = client.Authenticate(newXOAUTH2Client(p.Username, p.Password))
	} else {
		authErr = client.Login(p.Username, p.Password).Wait()
	}
	if authErr != nil {
		p.closeLocked()
		classified := classifyIMAPLoginError(authErr)
		if p.authMode == imapAuthXOAUTH2 && errors.Is(classified, ErrIMAPAuth) && !refreshed && p.tokenRefresher != nil {
			tok, refreshErr := p.tokenRefresher(ctx, true)
			if refreshErr != nil {
				return false, fmt.Errorf("%w: %w", ErrIMAPAuth, refreshErr)
			}
			if tok != "" {
				p.Password = tok
				return p.connectWithRetryLocked(ctx, true)
			}
		}
		return false, classified
	}

	return true, nil
}

func classifyIMAPTLSError(err error) error {
	if err == nil {
		return nil
	}
	var unknownAuth x509.UnknownAuthorityError
	var certInvalid x509.CertificateInvalidError
	var hostErr x509.HostnameError
	var recordErr tls.RecordHeaderError
	var alertErr tls.AlertError
	if errors.As(err, &unknownAuth) ||
		errors.As(err, &certInvalid) ||
		errors.As(err, &hostErr) ||
		errors.As(err, &recordErr) ||
		errors.As(err, &alertErr) {
		return ErrTLSCertificate
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return ErrServerUnreachable
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return ErrServerUnreachable
	}
	return ErrTLSCertificate
}

func classifyIMAPStartTLSError(err error) error {
	if err == nil {
		return nil
	}
	// If the server explicitly rejected STARTTLS or does not advertise it,
	// treat it as a TLS error so callers know TLS could not be negotiated.
	var imapErr *imap.Error
	if errors.As(err, &imapErr) {
		return ErrTLSCertificate
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "starttls") || strings.Contains(lower, "tls") || strings.Contains(lower, "certificate") || strings.Contains(lower, "x509") {
		return ErrTLSCertificate
	}
	return classifyIMAPTLSError(err)
}

func classifyIMAPLoginError(err error) error {
	if err == nil {
		return nil
	}
	var imapErr *imap.Error
	if errors.As(err, &imapErr) {
		lower := strings.ToLower(imapErr.Text)
		if imapErr.Code == imap.ResponseCodeUnavailable ||
			strings.Contains(lower, "logindisabled") ||
			strings.Contains(lower, "login is disabled") ||
			strings.Contains(lower, "user is authenticated but not connected") ||
			strings.Contains(lower, "protocol is disabled") ||
			(strings.Contains(lower, "imap") && (strings.Contains(lower, "disabled") || strings.Contains(lower, "not enabled") || strings.Contains(lower, "enable imap"))) {
			return ErrIMAPDisabled
		}
		return ErrIMAPAuth
	}
	if isConnectionFailure(err) {
		return ErrServerUnreachable
	}
	return ErrIMAPAuth
}

func isIMAPSessionEnded(err error) bool {
	if err == nil {
		return false
	}
	if isConnectionFailure(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var imapErr *imap.Error
	if errors.As(err, &imapErr) && imapErr.Type == imap.StatusResponseTypeBye {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "client closed") || strings.Contains(lower, "connection closed")
}

// withClientLocked executes fn against an active IMAP session. For OAuth2
// sessions that outlive an access token, a dropped connection or expired-token
// failure triggers one forced token refresh and reconnect before retrying fn.
func (p *IMAPProvider) withClientLocked(ctx context.Context, fn func(*imapclient.Client) error) error {
	if p.client == nil {
		if ok, err := p.connectLocked(ctx); !ok || err != nil {
			return err
		}
	}
	err := fn(p.client)
	if err == nil {
		return nil
	}
	if p.authMode == imapAuthXOAUTH2 && p.tokenRefresher != nil && (isIMAPSessionEnded(err) || errors.Is(classifyIMAPLoginError(err), ErrIMAPAuth)) {
		p.closeLocked()
		tok, refreshErr := p.tokenRefresher(ctx, true)
		if refreshErr != nil {
			return fmt.Errorf("%w: %w", ErrIMAPAuth, refreshErr)
		}
		if tok == "" {
			return ErrIMAPAuth
		}
		p.Password = tok
		if ok, connErr := p.connectWithRetryLocked(ctx, true); !ok || connErr != nil {
			return connErr
		}
		return fn(p.client)
	}
	return err
}

// GetDirectoryListing lists IMAP mailboxes under dirPath when resourceType is
// "mails". Hierarchy delimiters are normalized into slash-separated paths while
// preserving the raw server mailbox name in Metadata.CustomProps["imap_mailbox"].
func (p *IMAPProvider) GetDirectoryListing(ctx context.Context, resourceType, dirPath string) ([]CloudResource, error) {
	if resourceType != "mails" {
		return nil, ErrUnsupportedResourceType
	}
	if err := validateStoragePath(dirPath); err != nil {
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	var mailboxes []*imap.ListData
	err := p.withClientLocked(ctx, func(c *imapclient.Client) error {
		var listErr error
		mailboxes, listErr = c.List("", "*", nil).Collect()
		return listErr
	})
	if err != nil {
		if errors.Is(err, ErrIMAPAuth) || errors.Is(err, ErrIMAPDisabled) || errors.Is(err, ErrTLSCertificate) || errors.Is(err, ErrServerUnreachable) {
			return nil, err
		}
		if isIMAPSessionEnded(err) {
			p.closeLocked()
			return nil, ErrServerUnreachable
		}
		return nil, errors.New("imap folder listing failed")
	}

	return buildIMAPDirectoryListing(mailboxes, dirPath), nil
}

// ListMailFolders returns every mailbox on the IMAP server with normalized
// slash paths, RFC 6154 SPECIAL-USE attributes, and resolved canonical roles.
func (p *IMAPProvider) ListMailFolders(ctx context.Context) ([]MailFolder, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	var mailboxes []*imap.ListData
	err := p.withClientLocked(ctx, func(c *imapclient.Client) error {
		var listErr error
		mailboxes, listErr = c.List("", "*", nil).Collect()
		return listErr
	})
	if err != nil {
		if errors.Is(err, ErrIMAPAuth) || errors.Is(err, ErrIMAPDisabled) || errors.Is(err, ErrTLSCertificate) || errors.Is(err, ErrServerUnreachable) {
			return nil, err
		}
		if isConnectionFailure(err) {
			p.closeLocked()
			return nil, ErrServerUnreachable
		}
		return nil, errors.New("imap folder listing failed")
	}

	return buildIMAPMailFolders(mailboxes), nil
}

func buildIMAPMailFolders(mailboxes []*imap.ListData) []MailFolder {
	byPath := make(map[string]MailFolder, len(mailboxes))
	for _, mb := range mailboxes {
		if mb == nil || mb.Mailbox == "" {
			continue
		}
		segs := splitIMAPMailbox(mb.Mailbox, mb.Delim)
		if len(segs) == 0 {
			continue
		}
		normPath := "/" + strings.Join(segs, "/")
		specialUse := specialUseAttr(mb.Attrs)
		role := DetectMailFolderRole(normPath, specialUse)
		noSelect := hasMailboxAttr(mb.Attrs, imap.MailboxAttrNoSelect) || hasMailboxAttr(mb.Attrs, imap.MailboxAttrNonExistent)
		hasChildren := hasMailboxAttr(mb.Attrs, imap.MailboxAttrHasChildren)
		delim := ""
		if mb.Delim != 0 {
			delim = string(mb.Delim)
		}
		byPath[normPath] = MailFolder{
			Path:        normPath,
			Name:        segs[len(segs)-1],
			Mailbox:     mb.Mailbox,
			Delimiter:   delim,
			SpecialUse:  specialUse,
			Role:        role,
			NoSelect:    noSelect,
			HasChildren: hasChildren,
		}
	}

	result := make([]MailFolder, 0, len(byPath))
	for _, f := range byPath {
		result = append(result, f)
	}
	sort.Slice(result, func(i, j int) bool {
		iInbox := strings.EqualFold(result[i].Path, "/INBOX")
		jInbox := strings.EqualFold(result[j].Path, "/INBOX")
		if iInbox != jInbox {
			return iInbox
		}
		return strings.ToLower(result[i].Path) < strings.ToLower(result[j].Path)
	})
	return result
}

func buildIMAPDirectoryListing(mailboxes []*imap.ListData, dirPath string) []CloudResource {
	trimmed := strings.Trim(strings.TrimSpace(dirPath), "/")
	var prefix []string
	if trimmed != "" {
		prefix = strings.Split(trimmed, "/")
	}

	type childEntry struct {
		resource    CloudResource
		hasChildren bool
		explicit    bool
	}
	children := make(map[string]*childEntry)

	for _, mb := range mailboxes {
		if mb == nil || mb.Mailbox == "" {
			continue
		}
		segs := splitIMAPMailbox(mb.Mailbox, mb.Delim)
		if len(segs) <= len(prefix) {
			continue
		}
		if !segmentsMatchPrefix(segs, prefix) {
			continue
		}

		childName := segs[len(prefix)]
		childPath := "/" + strings.Join(append(append([]string(nil), prefix...), childName), "/")
		entry, exists := children[childName]
		if !exists {
			entry = &childEntry{
				resource: CloudResource{
					Path:  childPath,
					Name:  childName,
					IsDir: true,
					Metadata: FileMetadata{
						CustomProps: map[string]string{},
					},
				},
			}
			children[childName] = entry
		}

		if len(segs) == len(prefix)+1 {
			entry.explicit = true
			entry.resource.Metadata.CustomProps["imap_mailbox"] = mb.Mailbox
			if mb.Delim != 0 {
				entry.resource.Metadata.CustomProps["imap_delimiter"] = string(mb.Delim)
			}
			if role := specialUseAttr(mb.Attrs); role != "" {
				entry.resource.Metadata.CustomProps["imap_special_use"] = role
			}
			if resolvedRole := DetectMailFolderRole(childPath, entry.resource.Metadata.CustomProps["imap_special_use"]); resolvedRole != "" {
				entry.resource.Metadata.CustomProps["imap_role"] = resolvedRole
			}
			if hasMailboxAttr(mb.Attrs, imap.MailboxAttrNoSelect) || hasMailboxAttr(mb.Attrs, imap.MailboxAttrNonExistent) {
				entry.resource.Metadata.CustomProps["imap_noselect"] = "true"
			} else {
				delete(entry.resource.Metadata.CustomProps, "imap_noselect")
			}
			if hasMailboxAttr(mb.Attrs, imap.MailboxAttrHasChildren) {
				entry.hasChildren = true
			}
		} else {
			entry.hasChildren = true
			if !entry.explicit {
				entry.resource.Metadata.CustomProps["imap_noselect"] = "true"
			}
		}
	}

	result := make([]CloudResource, 0, len(children))
	for _, entry := range children {
		if entry.hasChildren {
			entry.resource.Metadata.CustomProps["imap_has_children"] = "true"
		}
		result = append(result, entry.resource)
	}

	sort.Slice(result, func(i, j int) bool {
		if len(prefix) == 0 {
			iInbox := strings.EqualFold(result[i].Name, "INBOX")
			jInbox := strings.EqualFold(result[j].Name, "INBOX")
			if iInbox != jInbox {
				return iInbox
			}
		}
		return strings.ToLower(result[i].Name) < strings.ToLower(result[j].Name)
	})

	return result
}

func splitIMAPMailbox(mailbox string, delim rune) []string {
	if delim == 0 {
		return []string{mailbox}
	}
	raw := strings.Split(mailbox, string(delim))
	out := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func segmentsMatchPrefix(segs, prefix []string) bool {
	for i := range prefix {
		if segs[i] != prefix[i] {
			return false
		}
	}
	return true
}

func hasMailboxAttr(attrs []imap.MailboxAttr, target imap.MailboxAttr) bool {
	for _, attr := range attrs {
		if strings.EqualFold(string(attr), string(target)) {
			return true
		}
	}
	return false
}

func specialUseAttr(attrs []imap.MailboxAttr) string {
	for _, attr := range attrs {
		switch strings.ToLower(string(attr)) {
		case `\sent`:
			return "sent"
		case `\drafts`:
			return "drafts"
		case `\trash`:
			return "trash"
		case `\junk`:
			return "junk"
		case `\archive`:
			return "archive"
		case `\all`:
			return "all"
		case `\flagged`:
			return "flagged"
		case `\important`:
			return "important"
		}
	}
	return ""
}

func (p *IMAPProvider) InspectResource(_ context.Context, resourceType, _ string) (CloudResource, error) {
	if resourceType != "mails" {
		return CloudResource{}, ErrUnsupportedResourceType
	}
	return CloudResource{}, ErrCapabilityUnsupported
}

func (p *IMAPProvider) StreamDownload(_ context.Context, resourceType, _ string) (io.ReadCloser, error) {
	if resourceType != "mails" {
		return nil, ErrUnsupportedResourceType
	}
	return nil, ErrCapabilityUnsupported
}

func (p *IMAPProvider) StreamUpload(_ context.Context, resourceType, _ string, _ io.Reader, _ int64) error {
	if resourceType != "mails" {
		return ErrUnsupportedResourceType
	}
	return ErrCapabilityUnsupported
}

func (p *IMAPProvider) StreamUploadChunked(_ context.Context, resourceType, _ string, _ io.Reader, _ int64, _ chan<- int64) error {
	if resourceType != "mails" {
		return ErrUnsupportedResourceType
	}
	return ErrCapabilityUnsupported
}

func (p *IMAPProvider) DeleteFile(_ context.Context, resourceType, _ string) error {
	if resourceType != "mails" {
		return ErrUnsupportedResourceType
	}
	return ErrCapabilityUnsupported
}

func (p *IMAPProvider) CreateDirectory(ctx context.Context, resourceType, dirPath string) error {
	if resourceType != "mails" {
		return ErrUnsupportedResourceType
	}
	if err := validateStoragePath(dirPath); err != nil {
		return err
	}
	trimmed := strings.Trim(strings.TrimSpace(dirPath), "/")
	if trimmed == "" || strings.EqualFold(trimmed, "INBOX") {
		return nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.ensureConnectedLocked(ctx); err != nil {
		return err
	}
	_, err := p.ensureMailboxLocked(trimmed)
	return err
}

func (p *IMAPProvider) ensureConnectedLocked(ctx context.Context) error {
	if p.client != nil {
		return nil
	}
	ok, err := p.connectLocked(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotConnected
	}
	return nil
}

func (p *IMAPProvider) discoverDelimiterLocked() rune {
	if p.delimiter != 0 {
		return p.delimiter
	}
	mailboxes, err := p.client.List("", "*", nil).Collect()
	if err == nil {
		for _, mb := range mailboxes {
			if mb != nil && mb.Delim != 0 {
				p.delimiter = mb.Delim
				return p.delimiter
			}
		}
	}
	p.delimiter = '/'
	return p.delimiter
}

func (p *IMAPProvider) resolveMailboxNameLocked(folderPath string) string {
	trimmed := strings.Trim(strings.TrimSpace(folderPath), "/")
	if trimmed == "" || strings.EqualFold(trimmed, "INBOX") {
		return "INBOX"
	}
	delim := p.discoverDelimiterLocked()
	if delim == '/' {
		return trimmed
	}
	return strings.ReplaceAll(trimmed, "/", string(delim))
}

func (p *IMAPProvider) ensureMailboxLocked(folderPath string) (string, error) {
	trimmed := strings.Trim(strings.TrimSpace(folderPath), "/")
	if trimmed == "" || strings.EqualFold(trimmed, "INBOX") {
		return "INBOX", nil
	}
	delim := p.discoverDelimiterLocked()
	segments := strings.Split(trimmed, "/")
	var current string
	for _, seg := range segments {
		if seg == "" {
			continue
		}
		if current == "" {
			current = seg
		} else {
			current = current + string(delim) + seg
		}
		if strings.EqualFold(current, "INBOX") {
			continue
		}
		if err := p.client.Create(current, nil).Wait(); err != nil {
			var imapErr *imap.Error
			if errors.As(err, &imapErr) && (imapErr.Code == imap.ResponseCodeAlreadyExists || strings.Contains(strings.ToLower(imapErr.Text), "already exists")) {
				continue
			}
			if isConnectionFailure(err) {
				p.closeLocked()
				return "", ErrServerUnreachable
			}
			return "", fmt.Errorf("imap create mailbox failed: %w", err)
		}
	}
	return current, nil
}

// ListMailMessages opens folderPath read-only (EXAMINE) and fetches metadata
// and key headers for every message using BODY.PEEK so source state is never
// modified.
func (p *IMAPProvider) ListMailMessages(ctx context.Context, folderPath string) ([]MailMessage, error) {
	if err := validateStoragePath(folderPath); err != nil {
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.ensureConnectedLocked(ctx); err != nil {
		return nil, err
	}

	mbName := p.resolveMailboxNameLocked(folderPath)
	selData, err := p.client.Select(mbName, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		if isConnectionFailure(err) {
			p.closeLocked()
			return nil, ErrServerUnreachable
		}
		return nil, fmt.Errorf("imap examine folder failed: %w", err)
	}
	if selData.NumMessages == 0 {
		return nil, nil
	}

	var seqSet imap.UIDSet
	seqSet.AddRange(1, 0) // 1:*
	headerSection := &imap.FetchItemBodySection{
		Specifier:    imap.PartSpecifierHeader,
		HeaderFields: []string{"Message-ID", "Date", "From", "Subject"},
		Peek:         true,
	}
	fetchOpts := &imap.FetchOptions{
		UID:          true,
		Flags:        true,
		InternalDate: true,
		RFC822Size:   true,
		BodySection:  []*imap.FetchItemBodySection{headerSection},
	}

	buffers, err := p.client.Fetch(seqSet, fetchOpts).Collect()
	if err != nil {
		if classified := p.classifyIMAPErrorLocked(err); classified != nil {
			return nil, classified
		}
		return nil, fmt.Errorf("imap fetch headers failed: %w", err)
	}

	normFolder := "/" + strings.Trim(strings.TrimSpace(folderPath), "/")
	out := make([]MailMessage, 0, len(buffers))
	for _, buf := range buffers {
		stdFlags, keywords := splitIMAPFlags(buf.Flags)
		var hdrBytes []byte
		for _, sec := range buf.BodySection {
			if len(sec.Bytes) > 0 {
				hdrBytes = sec.Bytes
				break
			}
		}
		msgID, dateStr, fromStr, subjStr := ParseMailHeaders(hdrBytes)
		out = append(out, MailMessage{
			Folder:       normFolder,
			Mailbox:      mbName,
			UIDValidity:  selData.UIDValidity,
			UID:          uint32(buf.UID),
			Size:         buf.RFC822Size,
			InternalDate: buf.InternalDate,
			Flags:        stdFlags,
			Keywords:     keywords,
			MessageID:    msgID,
			Date:         dateStr,
			From:         fromStr,
			Subject:      subjStr,
		})
	}
	if p.hasGmailExtLocked() && len(out) > 0 {
		if gmailMeta, gmErr := p.fetchGmailMetaLocked(ctx, mbName, "1:*"); gmErr == nil {
			for i := range out {
				if meta, ok := gmailMeta[out[i].UID]; ok {
					out[i].GmailMsgID = meta.GmailMsgID
					out[i].Labels = meta.Labels
				}
			}
		}
	}
	return out, nil
}

func (p *IMAPProvider) hasGmailExtLocked() bool {
	return p.client != nil && p.client.Caps().Has(imap.Cap("X-GM-EXT-1"))
}

// SupportsGmailLabels reports whether the connected IMAP server advertises
// Gmail's X-GM-EXT-1 extension.
func (p *IMAPProvider) SupportsGmailLabels(ctx context.Context) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ensureConnectedLocked(ctx); err != nil {
		return false, err
	}
	return p.hasGmailExtLocked(), nil
}

// FindMailDuplicateWithLabels inspects targetFolder read-only (EXAMINE) and
// returns the matching message's IMAP identity and Gmail labels if present.
func (p *IMAPProvider) FindMailDuplicateWithLabels(ctx context.Context, targetFolder string, q MailDuplicateQuery) (MailDuplicateMatch, error) {
	if err := validateStoragePath(targetFolder); err != nil {
		return MailDuplicateMatch{}, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.ensureConnectedLocked(ctx); err != nil {
		return MailDuplicateMatch{}, err
	}

	mbName := p.resolveMailboxNameLocked(targetFolder)
	selData, err := p.client.Select(mbName, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		var imapErr *imap.Error
		if errors.As(err, &imapErr) {
			return MailDuplicateMatch{}, nil
		}
		if isConnectionFailure(err) {
			p.closeLocked()
			return MailDuplicateMatch{}, ErrServerUnreachable
		}
		return MailDuplicateMatch{}, fmt.Errorf("imap duplicate check examine failed: %w", err)
	}
	if selData.NumMessages == 0 {
		return MailDuplicateMatch{}, nil
	}

	var seqSet imap.UIDSet
	seqSet.AddRange(1, 0)
	headerSection := &imap.FetchItemBodySection{
		Specifier:    imap.PartSpecifierHeader,
		HeaderFields: []string{"Message-ID", "Date", "From", "Subject"},
		Peek:         true,
	}
	buffers, err := p.client.Fetch(seqSet, &imap.FetchOptions{
		UID:         true,
		RFC822Size:  true,
		BodySection: []*imap.FetchItemBodySection{headerSection},
	}).Collect()
	if err != nil {
		if isConnectionFailure(err) {
			p.closeLocked()
			return MailDuplicateMatch{}, ErrServerUnreachable
		}
		return MailDuplicateMatch{}, fmt.Errorf("imap duplicate check fetch failed: %w", err)
	}

	for _, buf := range buffers {
		var hdrBytes []byte
		for _, sec := range buf.BodySection {
			if len(sec.Bytes) > 0 {
				hdrBytes = sec.Bytes
				break
			}
		}
		msgID, dateStr, fromStr, subjStr := ParseMailHeaders(hdrBytes)
		candidate := MailDuplicateQuery{
			MessageID: msgID,
			Date:      dateStr,
			From:      fromStr,
			Subject:   subjStr,
			Size:      buf.RFC822Size,
		}
		if MailDuplicateMatches(q, candidate) {
			match := MailDuplicateMatch{
				Found:       true,
				Mailbox:     mbName,
				UIDValidity: selData.UIDValidity,
				UID:         uint32(buf.UID),
			}
			if p.hasGmailExtLocked() {
				if gm, gmErr := p.fetchGmailMetaLocked(ctx, mbName, strconv.FormatUint(uint64(buf.UID), 10)); gmErr == nil {
					if meta, ok := gm[uint32(buf.UID)]; ok {
						match.Labels = meta.Labels
					}
				}
			}
			return match, nil
		}
	}
	return MailDuplicateMatch{}, nil
}

// ApplyMailLabels applies Gmail labels to an existing message via
// UID STORE +X-GM-LABELS. User labels are ensured as mailboxes if needed.
func (p *IMAPProvider) ApplyMailLabels(ctx context.Context, mailbox string, uidValidity, uid uint32, labels []string) ([]string, []string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.ensureConnectedLocked(ctx); err != nil {
		return nil, nil, err
	}
	if !p.hasGmailExtLocked() {
		return nil, nil, ErrCapabilityUnsupported
	}
	return p.storeGmailLabelsLocked(ctx, mailbox, uidValidity, uid, labels)
}

// StreamMailMessage opens mailbox read-only (EXAMINE) and streams the raw
// RFC 5322 message via BODY.PEEK[] through an in-memory pipe without touching
// disk or setting the \Seen flag.
func (p *IMAPProvider) StreamMailMessage(ctx context.Context, mailbox string, uidValidity, uid uint32) (io.ReadCloser, error) {
	p.mu.Lock()
	if err := p.ensureConnectedLocked(ctx); err != nil {
		p.mu.Unlock()
		return nil, err
	}

	selData, err := p.client.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		if isConnectionFailure(err) {
			p.closeLocked()
			p.mu.Unlock()
			return nil, ErrServerUnreachable
		}
		p.mu.Unlock()
		return nil, fmt.Errorf("imap examine mailbox failed: %w", err)
	}
	if uidValidity != 0 && selData.UIDValidity != uidValidity {
		p.mu.Unlock()
		return nil, ErrNotFound
	}

	var seqSet imap.UIDSet
	seqSet.AddNum(imap.UID(uid))
	bodySection := &imap.FetchItemBodySection{Peek: true}
	fetchCmd := p.client.Fetch(seqSet, &imap.FetchOptions{
		UID:         true,
		BodySection: []*imap.FetchItemBodySection{bodySection},
	})

	pr, pw := io.Pipe()
	go func() {
		defer p.mu.Unlock()
		var fetchErr error
		found := false
		for {
			msg := fetchCmd.Next()
			if msg == nil {
				break
			}
			for {
				item := msg.Next()
				if item == nil {
					break
				}
				if bodyData, ok := item.(imapclient.FetchItemDataBodySection); ok {
					found = true
					if _, copyErr := io.Copy(pw, bodyData.Literal); copyErr != nil {
						fetchErr = copyErr
					}
				}
			}
		}
		if closeErr := fetchCmd.Close(); closeErr != nil && fetchErr == nil {
			fetchErr = closeErr
		}
		if fetchErr != nil {
			if classified := p.classifyIMAPErrorLocked(fetchErr); classified != nil {
				fetchErr = classified
			}
		}
		if fetchErr == nil && !found {
			fetchErr = ErrNotFound
		}
		_ = pw.CloseWithError(fetchErr)
	}()

	return pr, nil
}

// FindMailDuplicate inspects targetFolder read-only (EXAMINE) and checks
// whether a message matching q already exists.
func (p *IMAPProvider) FindMailDuplicate(ctx context.Context, targetFolder string, q MailDuplicateQuery) (bool, error) {
	if err := validateStoragePath(targetFolder); err != nil {
		return false, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.ensureConnectedLocked(ctx); err != nil {
		return false, err
	}

	mbName := p.resolveMailboxNameLocked(targetFolder)
	selData, err := p.client.Select(mbName, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		var imapErr *imap.Error
		if errors.As(err, &imapErr) {
			// Target folder does not exist yet -> definitely no duplicate.
			return false, nil
		}
		if isConnectionFailure(err) {
			p.closeLocked()
			return false, ErrServerUnreachable
		}
		return false, fmt.Errorf("imap duplicate check examine failed: %w", err)
	}
	if selData.NumMessages == 0 {
		return false, nil
	}

	var seqSet imap.UIDSet
	seqSet.AddRange(1, 0)
	headerSection := &imap.FetchItemBodySection{
		Specifier:    imap.PartSpecifierHeader,
		HeaderFields: []string{"Message-ID", "Date", "From", "Subject"},
		Peek:         true,
	}
	buffers, err := p.client.Fetch(seqSet, &imap.FetchOptions{
		UID:         true,
		RFC822Size:  true,
		BodySection: []*imap.FetchItemBodySection{headerSection},
	}).Collect()
	if err != nil {
		if classified := p.classifyIMAPErrorLocked(err); classified != nil {
			return false, classified
		}
		return false, fmt.Errorf("imap duplicate check fetch failed: %w", err)
	}

	for _, buf := range buffers {
		var hdrBytes []byte
		for _, sec := range buf.BodySection {
			if len(sec.Bytes) > 0 {
				hdrBytes = sec.Bytes
				break
			}
		}
		msgID, dateStr, fromStr, subjStr := ParseMailHeaders(hdrBytes)
		candidate := MailDuplicateQuery{
			MessageID: msgID,
			Date:      dateStr,
			From:      fromStr,
			Subject:   subjStr,
			Size:      buf.RFC822Size,
		}
		if MailDuplicateMatches(q, candidate) {
			return true, nil
		}
	}
	return false, nil
}

// AppendMailMessage streams a message into targetFolder with its received date,
// standard flags, and supported custom keywords, then verifies existence and
// stored size on the target.
func (p *IMAPProvider) AppendMailMessage(ctx context.Context, targetFolder string, body io.Reader, size int64, opts MailAppendOptions) (MailAppendResult, error) {
	if err := validateStoragePath(targetFolder); err != nil {
		return MailAppendResult{}, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.ensureConnectedLocked(ctx); err != nil {
		return MailAppendResult{}, err
	}

	mbName, err := p.ensureMailboxLocked(targetFolder)
	if err != nil {
		return MailAppendResult{}, err
	}

	// Check PERMANENTFLAGS via EXAMINE to determine whether custom keywords are supported.
	supportsKeywords := true
	if selData, selErr := p.client.Select(mbName, &imap.SelectOptions{ReadOnly: true}).Wait(); selErr == nil {
		if len(selData.PermanentFlags) > 0 {
			supportsKeywords = false
			for _, pf := range selData.PermanentFlags {
				if pf == imap.FlagWildcard {
					supportsKeywords = true
					break
				}
			}
		}
	}

	appendFlags := make([]imap.Flag, 0, len(opts.Flags)+len(opts.Keywords))
	for _, f := range opts.Flags {
		if f != "" {
			appendFlags = append(appendFlags, imap.Flag(f))
		}
	}
	var droppedKeywords []string
	for _, kw := range opts.Keywords {
		if kw == "" {
			continue
		}
		if supportsKeywords {
			appendFlags = append(appendFlags, imap.Flag(kw))
		} else {
			droppedKeywords = append(droppedKeywords, kw)
		}
	}

	appendOpts := &imap.AppendOptions{
		Flags: appendFlags,
		Time:  opts.InternalDate,
	}
	appendCmd := p.client.Append(mbName, size, appendOpts)
	if _, err := io.Copy(appendCmd, body); err != nil {
		_ = appendCmd.Close()
		if isConnectionFailure(err) {
			p.closeLocked()
			return MailAppendResult{}, ErrServerUnreachable
		}
		return MailAppendResult{}, fmt.Errorf("imap append stream failed: %w", err)
	}
	if err := appendCmd.Close(); err != nil {
		if isConnectionFailure(err) {
			p.closeLocked()
			return MailAppendResult{}, ErrServerUnreachable
		}
		return MailAppendResult{}, fmt.Errorf("imap append close failed: %w", err)
	}
	appendData, err := appendCmd.Wait()
	if err != nil {
		return MailAppendResult{}, p.classifyAppendErrorLocked(err)
	}

	uidValidity := appendData.UIDValidity
	uid := uint32(appendData.UID)
	storedSize := int64(-1)

	// Verify existence and stored size on the target immediately after APPEND.
	if selData, selErr := p.client.Select(mbName, &imap.SelectOptions{ReadOnly: true}).Wait(); selErr == nil {
		if uidValidity == 0 {
			uidValidity = selData.UIDValidity
		}
		if uid != 0 {
			var seqSet imap.UIDSet
			seqSet.AddNum(imap.UID(uid))
			if bufs, fetchErr := p.client.Fetch(seqSet, &imap.FetchOptions{UID: true, RFC822Size: true}).Collect(); fetchErr == nil && len(bufs) > 0 {
				storedSize = bufs[0].RFC822Size
			}
		} else if selData.NumMessages > 0 {
			var seqSet imap.SeqSet
			seqSet.AddNum(selData.NumMessages)
			if bufs, fetchErr := p.client.Fetch(seqSet, &imap.FetchOptions{UID: true, RFC822Size: true}).Collect(); fetchErr == nil && len(bufs) > 0 {
				uid = uint32(bufs[0].UID)
				storedSize = bufs[0].RFC822Size
			}
		}
	}
	if storedSize < 0 {
		return MailAppendResult{}, errors.New("imap post-append verification failed: stored message not found")
	}

	return MailAppendResult{
		TargetResourceID: fmt.Sprintf("%s\x00%d\x00%d", mbName, uidValidity, uid),
		Mailbox:          mbName,
		UIDValidity:      uidValidity,
		UID:              uid,
		StoredSize:       storedSize,
		DroppedKeywords:  droppedKeywords,
	}, nil
}

// classifyIMAPErrorLocked maps common IMAP command errors (temporary provider
// rate/bandwidth limits, auth failures, connection failures) to typed sentinel
// errors. Returns nil when err should be handled by the caller's operation-
// specific fallback.
func (p *IMAPProvider) classifyIMAPErrorLocked(err error) error {
	if err == nil {
		return nil
	}
	var imapErr *imap.Error
	if errors.As(err, &imapErr) {
		lower := strings.ToLower(imapErr.Text)
		if isIMAPRateLimitError(imapErr.Code, lower) {
			return fmt.Errorf("%w: %w", ErrIMAPRateLimit, &RetryAfterError{After: DefaultIMAPRateLimitDelay})
		}
		if imapErr.Code == imap.ResponseCodeAuthenticationFailed ||
			strings.Contains(lower, "authentication failed") ||
			strings.Contains(lower, "invalid credentials") {
			return ErrIMAPAuth
		}
		return nil
	}
	if isConnectionFailure(err) {
		p.closeLocked()
		return ErrServerUnreachable
	}
	return nil
}

func isIMAPRateLimitError(code imap.ResponseCode, lowerText string) bool {
	if code == imap.ResponseCodeLimit {
		return true
	}
	if code == imap.ResponseCodeOverQuota {
		return false
	}
	for _, marker := range []string{
		"bandwidth",
		"rate limit",
		"daily limit",
		"limit exceeded",
		"too many simultaneous",
		"too many requests",
		"throttl",
		"try again later",
		"temporarily unavailable",
	} {
		if strings.Contains(lowerText, marker) {
			return true
		}
	}
	return code == imap.ResponseCodeUnavailable && strings.Contains(lowerText, "limit")
}

func (p *IMAPProvider) classifyAppendErrorLocked(err error) error {
	if err == nil {
		return nil
	}
	var imapErr *imap.Error
	if errors.As(err, &imapErr) {
		lower := strings.ToLower(imapErr.Text)
		if isIMAPRateLimitError(imapErr.Code, lower) {
			return fmt.Errorf("%w: %w", ErrIMAPRateLimit, &RetryAfterError{After: DefaultIMAPRateLimitDelay})
		}
		if imapErr.Code == imap.ResponseCodeOverQuota ||
			strings.Contains(lower, "overquota") ||
			strings.Contains(lower, "quota") ||
			strings.Contains(lower, "mailbox full") ||
			strings.Contains(lower, "mailbox is full") {
			return ErrIMAPMailboxFull
		}
		if imapErr.Code == imap.ResponseCodeAuthenticationFailed ||
			strings.Contains(lower, "authentication failed") ||
			strings.Contains(lower, "invalid credentials") {
			return ErrIMAPAuth
		}
		reason := strings.TrimSpace(imapErr.Text)
		if reason == "" {
			reason = "rejected by target server"
		}
		return fmt.Errorf("%w: %s", ErrIMAPMessageRejected, reason)
	}
	if isConnectionFailure(err) {
		p.closeLocked()
		return ErrServerUnreachable
	}
	return fmt.Errorf("imap append failed: %w", err)
}

func splitIMAPFlags(flags []imap.Flag) (stdFlags []string, keywords []string) {
	for _, f := range flags {
		s := string(f)
		switch strings.ToLower(s) {
		case `\seen`:
			stdFlags = append(stdFlags, `\Seen`)
		case `\answered`:
			stdFlags = append(stdFlags, `\Answered`)
		case `\flagged`:
			stdFlags = append(stdFlags, `\Flagged`)
		case `\draft`:
			stdFlags = append(stdFlags, `\Draft`)
		case `\deleted`, `\recent`:
			// Do not migrate \Deleted or server-managed \Recent flags.
		default:
			if !strings.HasPrefix(s, `\`) && s != "" {
				keywords = append(keywords, s)
			}
		}
	}
	return stdFlags, keywords
}

func (p *IMAPProvider) RenameFile(_ context.Context, resourceType, _, _ string) error {
	if resourceType != "mails" {
		return ErrUnsupportedResourceType
	}
	return ErrCapabilityUnsupported
}

func (p *IMAPProvider) FileExists(_ context.Context, resourceType, _ string) (bool, int64, error) {
	if resourceType != "mails" {
		return false, 0, ErrUnsupportedResourceType
	}
	return false, 0, ErrCapabilityUnsupported
}

func (p *IMAPProvider) GetFileHash(_ context.Context, resourceType, _ string) (string, error) {
	if resourceType != "mails" {
		return "", ErrUnsupportedResourceType
	}
	return "", ErrHashNotSupported
}

func (p *IMAPProvider) CreateParentDirectories(_ context.Context, resourceType, _ string) error {
	if resourceType != "mails" {
		return ErrUnsupportedResourceType
	}
	return ErrCapabilityUnsupported
}

func (p *IMAPProvider) effectiveProviderType() string {
	if p != nil && p.providerType != "" {
		return p.providerType
	}
	return "imap"
}

func (p *IMAPProvider) SupportsAtomicRename() bool {
	if p == nil {
		return defaultProviderCatalogue.supportsAtomicRename("imap")
	}
	return p.supportsAtomicRename(p.effectiveProviderType())
}

func (p *IMAPProvider) VerificationMode() VerificationMode {
	if p == nil {
		return defaultProviderCatalogue.verificationMode("imap")
	}
	return p.verificationMode(p.effectiveProviderType())
}
