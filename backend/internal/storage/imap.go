package storage

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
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
	// imapConnectionLimitDelay is the wait after a server refused one more session.
	imapConnectionLimitDelay = 5 * time.Minute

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

	// sessions holds the connections behind client and gmailExt.
	sessions imapSessions

	mu        sync.Mutex
	client    *imapclient.Client
	conn      net.Conn
	gmailExt  *imapGmailExtSession
	delimiter rune
	// namespacePrefix is the personal namespace prefix, for example "INBOX." on
	// servers that only allow folders below the inbox.
	namespacePrefix string
	// knownMailboxes holds the raw names seen in the last folder discovery.
	knownMailboxes map[string]bool
	layoutKnown    bool
	// allMailFolder is the path of the folder with the role \All.
	allMailFolder string
}

var (
	_ StorageProvider  = (*IMAPProvider)(nil)
	_ MailSource       = (*IMAPProvider)(nil)
	_ MailTarget       = (*IMAPProvider)(nil)
	_ MailLabelTarget  = (*IMAPProvider)(nil)
	_ MailFolderLister = (*IMAPProvider)(nil)
	_ MailFolderSizer  = (*IMAPProvider)(nil)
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
	conn, err := dialFn(ctx, "tcp", net.JoinHostPort(p.Host, p.Port))
	if err != nil {
		return nil, err
	}
	return p.sessions.add(conn), nil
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
	ctx, cancel := context.WithTimeout(context.Background(), imapLogoutTimeout)
	defer cancel()
	defer p.beginLocked(ctx)()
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
	if ctx == nil {
		ctx = context.Background()
	}
	defer p.beginLocked(ctx)()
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
		if isIMAPRateLimitError(imapErr.Code, lower) {
			return imapRateLimitError(lower)
		}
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

// withClientLocked executes fn against an active IMAP session. A dropped session
// is opened again once before retrying fn. For OAuth2 sessions that outlive an
// access token, a dropped connection or expired-token failure also forces a token
// refresh first.
func (p *IMAPProvider) withClientLocked(ctx context.Context, fn func(*imapclient.Client) error) error {
	if err := p.ensureConnectedLocked(ctx); err != nil {
		return err
	}
	err := fn(p.client)
	if err == nil || ctx.Err() != nil {
		return err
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
	if isIMAPSessionEnded(err) {
		p.closeLocked()
		if connErr := p.ensureConnectedLocked(ctx); connErr != nil {
			return connErr
		}
		return fn(p.client)
	}
	return err
}

// GetDirectoryListing lists IMAP mailboxes under dirPath when resourceType is
// "mails". Hierarchy delimiters are normalized into slash-separated paths while
// preserving the raw server mailbox name in Metadata.CustomProps["imap_mailbox"].
func (p *IMAPProvider) GetDirectoryListing(ctx context.Context, resourceType, dirPath string) (_ []CloudResource, err error) {
	if resourceType != "mails" {
		return nil, ErrUnsupportedResourceType
	}
	if err := validateStoragePath(dirPath); err != nil {
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.beginLocked(ctx)()
	defer func() { err = imapOperationError(ctx, err) }()

	var mailboxes []*imap.ListData
	err = p.withClientLocked(ctx, func(c *imapclient.Client) error {
		var listErr error
		mailboxes, listErr = c.List("", "*", nil).Collect()
		return listErr
	})
	if err != nil {
		return nil, p.classifyListErrorLocked(err)
	}

	return buildIMAPDirectoryListing(mailboxes, dirPath), nil
}

// ListMailFolders returns every mailbox on the IMAP server with normalized
// slash paths, RFC 6154 SPECIAL-USE attributes, and resolved canonical roles.
func (p *IMAPProvider) ListMailFolders(ctx context.Context) (_ []MailFolder, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.beginLocked(ctx)()
	defer func() { err = imapOperationError(ctx, err) }()

	var mailboxes []*imap.ListData
	err = p.withClientLocked(ctx, func(c *imapclient.Client) error {
		var listErr error
		mailboxes, listErr = c.List("", "*", nil).Collect()
		return listErr
	})
	if err != nil {
		return nil, p.classifyListErrorLocked(err)
	}

	return buildIMAPMailFolders(mailboxes), nil
}

// classifyListErrorLocked keeps errors that are already typed and maps the rest
// of a failed folder listing.
func (p *IMAPProvider) classifyListErrorLocked(err error) error {
	for _, typed := range []error{ErrIMAPAuth, ErrIMAPDisabled, ErrTLSCertificate, ErrServerUnreachable, ErrIMAPRateLimit} {
		if errors.Is(err, typed) {
			return err
		}
	}
	if classified := p.classifyIMAPErrorLocked(err); classified != nil {
		return classified
	}
	if isIMAPSessionEnded(err) {
		p.closeLocked()
		return ErrServerUnreachable
	}
	return errors.New("imap folder listing failed")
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

func (p *IMAPProvider) CreateDirectory(ctx context.Context, resourceType, dirPath string) (err error) {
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
	defer p.beginLocked(ctx)()
	defer func() { err = imapOperationError(ctx, err) }()

	if err := p.ensureConnectedLocked(ctx); err != nil {
		return err
	}
	_, err = p.ensureMailboxLocked(trimmed)
	return err
}

func (p *IMAPProvider) ensureConnectedLocked(ctx context.Context) error {
	if p.client != nil {
		select {
		case <-p.client.Closed():
			p.closeLocked()
		default:
			return nil
		}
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

// discoverLayoutLocked loads the hierarchy delimiter, the personal namespace
// prefix, and the existing mailbox names once per provider instance.
func (p *IMAPProvider) discoverLayoutLocked() {
	if p.layoutKnown {
		return
	}
	mailboxes, err := p.client.List("", "*", nil).Collect()
	if err == nil {
		p.knownMailboxes = make(map[string]bool, len(mailboxes))
		for _, mb := range mailboxes {
			if mb == nil {
				continue
			}
			if !hasMailboxAttr(mb.Attrs, imap.MailboxAttrNoSelect) && !hasMailboxAttr(mb.Attrs, imap.MailboxAttrNonExistent) {
				p.knownMailboxes[mb.Mailbox] = true
			}
			if p.delimiter == 0 && mb.Delim != 0 {
				p.delimiter = mb.Delim
			}
			if specialUseAttr(mb.Attrs) == MailRoleAll {
				p.allMailFolder = "/" + strings.Join(splitIMAPMailbox(mb.Mailbox, mb.Delim), "/")
			}
		}
		p.layoutKnown = true
	}
	if p.client.Caps().Has(imap.CapNamespace) {
		if ns, nsErr := p.client.Namespace().Wait(); nsErr == nil && len(ns.Personal) > 0 {
			p.namespacePrefix = ns.Personal[0].Prefix
			if p.delimiter == 0 {
				p.delimiter = ns.Personal[0].Delim
			}
		}
	}
	if p.delimiter == 0 {
		p.delimiter = '/'
	}
}

// mailboxSegmentsLocked converts a slash-separated folder path to the raw
// mailbox name segments of the server. A delimiter inside a segment would
// create an extra level, so it is replaced.
func (p *IMAPProvider) mailboxSegmentsLocked(folderPath string) []string {
	p.discoverLayoutLocked()
	segments := splitIMAPMailbox(strings.Trim(strings.TrimSpace(folderPath), "/"), '/')
	if p.delimiter == '/' {
		return segments
	}
	replacement := "_"
	if p.delimiter == '_' {
		replacement = "-"
	}
	for i, seg := range segments {
		segments[i] = strings.ReplaceAll(seg, string(p.delimiter), replacement)
	}
	return segments
}

func (p *IMAPProvider) resolveMailboxNameLocked(folderPath string) string {
	trimmed := strings.Trim(strings.TrimSpace(folderPath), "/")
	if trimmed == "" || strings.EqualFold(trimmed, "INBOX") {
		return "INBOX"
	}
	segments := p.mailboxSegmentsLocked(folderPath)
	name := strings.Join(segments, string(p.delimiter))
	if p.namespacePrefix == "" || p.knownMailboxes[name] || hasPrefixFold(name, p.namespacePrefix) {
		return name
	}
	return p.namespacePrefix + name
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func (p *IMAPProvider) ensureMailboxLocked(folderPath string) (string, error) {
	full := p.resolveMailboxNameLocked(folderPath)
	if full == "INBOX" || p.knownMailboxes[full] {
		return full, nil
	}
	var current string
	for _, seg := range splitIMAPMailbox(full, p.delimiter) {
		if current == "" {
			current = seg
		} else {
			current += string(p.delimiter) + seg
		}
		if strings.EqualFold(current, "INBOX") || p.knownMailboxes[current] {
			continue
		}
		if err := p.client.Create(current, nil).Wait(); err != nil {
			var imapErr *imap.Error
			if errors.As(err, &imapErr) && (imapErr.Code == imap.ResponseCodeAlreadyExists || strings.Contains(strings.ToLower(imapErr.Text), "already exists")) {
				p.rememberMailboxLocked(current)
				continue
			}
			if classified := p.classifyIMAPErrorLocked(err); classified != nil {
				return "", classified
			}
			return "", fmt.Errorf("imap create mailbox failed: %w", err)
		}
		p.rememberMailboxLocked(current)
	}
	return full, nil
}

func (p *IMAPProvider) rememberMailboxLocked(name string) {
	if p.knownMailboxes == nil {
		p.knownMailboxes = make(map[string]bool)
	}
	p.knownMailboxes[name] = true
}

// ListMailMessages opens folderPath read-only (EXAMINE) and fetches metadata
// and key headers for every message using BODY.PEEK so source state is never
// modified.
func (p *IMAPProvider) ListMailMessages(ctx context.Context, folderPath string) (_ []MailMessage, err error) {
	if err := validateStoragePath(folderPath); err != nil {
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.beginLocked(ctx)()
	defer func() { err = imapOperationError(ctx, err) }()

	hadSession := p.client != nil
	msgs, err := p.listMailMessagesLocked(ctx, folderPath)
	if !hadSession || !errors.Is(err, ErrServerUnreachable) || ctx.Err() != nil {
		return msgs, err
	}
	// Long scans outlive idle timeouts and access tokens. Sign in again once; an
	// expired token is refreshed while connecting.
	return p.listMailMessagesLocked(ctx, folderPath)
}

func (p *IMAPProvider) listMailMessagesLocked(ctx context.Context, folderPath string) ([]MailMessage, error) {
	if err := p.ensureConnectedLocked(ctx); err != nil {
		return nil, err
	}

	mbName := p.resolveMailboxNameLocked(folderPath)
	selData, err := p.client.Select(mbName, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		if classified := p.classifyIMAPErrorLocked(err); classified != nil {
			return nil, classified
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

	buffers, err := collectMailHeaders(p.client.Fetch(seqSet, fetchOpts))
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
		// Without its labels a message looks archived and would be copied twice, so
		// a failed lookup must not pass as "no labels".
		gmailMeta, err := p.fetchGmailMetaLocked(ctx, mbName, "1:*")
		if err != nil {
			return nil, err
		}
		labelled := out[:0]
		for _, msg := range out {
			meta, ok := gmailMeta[msg.UID]
			if !ok {
				continue // Deleted between the two commands.
			}
			msg.GmailMsgID, msg.Labels = meta.GmailMsgID, meta.Labels
			labelled = append(labelled, msg)
		}
		out = labelled
	}
	return out, nil
}

// MailFolderSizes returns the total message size of each folder. It asks the
// server for the sum where STATUS=SIZE is available and otherwise adds up the
// message sizes without reading any message.
func (p *IMAPProvider) MailFolderSizes(ctx context.Context, folderPaths []string) (_ map[string]int64, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.beginLocked(ctx)()
	defer func() { err = imapOperationError(ctx, err) }()

	sizes := make(map[string]int64, len(folderPaths))
	for _, folderPath := range folderPaths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := validateStoragePath(folderPath); err != nil {
			return nil, err
		}
		if err := p.ensureConnectedLocked(ctx); err != nil {
			return nil, err
		}
		mailbox := p.resolveMailboxNameLocked(folderPath)
		size, err := p.mailFolderSizeLocked(mailbox)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if classified := p.classifyIMAPErrorLocked(err); classified != nil {
				return nil, classified
			}
			return nil, fmt.Errorf("imap folder size failed: %w", err)
		}
		sizes[folderPath] = size
	}
	return sizes, nil
}

func (p *IMAPProvider) mailFolderSizeLocked(mailbox string) (int64, error) {
	if p.client.Caps().Has(imap.CapStatusSize) {
		status, err := p.client.Status(mailbox, &imap.StatusOptions{Size: true}).Wait()
		if err != nil {
			return 0, err
		}
		if status.Size != nil {
			return *status.Size, nil
		}
	}
	selected, err := p.client.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return 0, err
	}
	if selected.NumMessages == 0 {
		return 0, nil
	}
	var all imap.UIDSet
	all.AddRange(1, 0) // 1:*
	messages, err := p.client.Fetch(all, &imap.FetchOptions{UID: true, RFC822Size: true}).Collect()
	if err != nil {
		return 0, err
	}
	var total int64
	for _, msg := range messages {
		total += msg.RFC822Size
	}
	return total, nil
}

func (p *IMAPProvider) hasGmailExtLocked() bool {
	return p.client != nil && p.client.Caps().Has(imap.Cap("X-GM-EXT-1"))
}

// SupportsGmailLabels reports whether the connected IMAP server advertises
// Gmail's X-GM-EXT-1 extension.
func (p *IMAPProvider) SupportsGmailLabels(ctx context.Context) (_ bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.beginLocked(ctx)()
	defer func() { err = imapOperationError(ctx, err) }()
	if err := p.ensureConnectedLocked(ctx); err != nil {
		return false, err
	}
	return p.hasGmailExtLocked(), nil
}

// AllMailFolder returns the folder that holds every message of a Gmail account.
func (p *IMAPProvider) AllMailFolder(ctx context.Context) (_ string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.beginLocked(ctx)()
	defer func() { err = imapOperationError(ctx, err) }()
	if err := p.ensureConnectedLocked(ctx); err != nil {
		return "", err
	}
	p.discoverLayoutLocked()
	if p.allMailFolder == "" {
		return "/[Gmail]/All Mail", nil
	}
	return p.allMailFolder, nil
}

// FindMailDuplicateWithLabels inspects targetFolder read-only (EXAMINE) and
// returns the matching message's IMAP identity and Gmail labels if present.
func (p *IMAPProvider) FindMailDuplicateWithLabels(ctx context.Context, targetFolder string, q MailDuplicateQuery) (_ MailDuplicateMatch, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.beginLocked(ctx)()
	defer func() { err = imapOperationError(ctx, err) }()

	match, err := p.findMailDuplicateLocked(ctx, targetFolder, q)
	if err != nil || !match.Found || !p.hasGmailExtLocked() {
		return match, err
	}
	meta, err := p.fetchGmailMetaLocked(ctx, match.Mailbox, strconv.FormatUint(uint64(match.UID), 10))
	if err != nil {
		return MailDuplicateMatch{}, err
	}
	match.Labels = meta[match.UID].Labels
	return match, nil
}

// FindMailDuplicate inspects targetFolder read-only (EXAMINE) and checks
// whether a message matching q already exists.
func (p *IMAPProvider) FindMailDuplicate(ctx context.Context, targetFolder string, q MailDuplicateQuery) (_ bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.beginLocked(ctx)()
	defer func() { err = imapOperationError(ctx, err) }()

	match, err := p.findMailDuplicateLocked(ctx, targetFolder, q)
	return match.Found, err
}

func (p *IMAPProvider) findMailDuplicateLocked(ctx context.Context, targetFolder string, q MailDuplicateQuery) (MailDuplicateMatch, error) {
	if err := validateStoragePath(targetFolder); err != nil {
		return MailDuplicateMatch{}, err
	}
	if err := p.ensureConnectedLocked(ctx); err != nil {
		return MailDuplicateMatch{}, err
	}

	mbName := p.resolveMailboxNameLocked(targetFolder)
	selData, err := p.client.Select(mbName, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		if classified := p.classifyIMAPErrorLocked(err); classified != nil {
			return MailDuplicateMatch{}, classified
		}
		var imapErr *imap.Error
		if errors.As(err, &imapErr) {
			// The target folder does not exist yet, so it holds no duplicate.
			return MailDuplicateMatch{}, nil
		}
		return MailDuplicateMatch{}, fmt.Errorf("imap duplicate check examine failed: %w", err)
	}
	if selData.NumMessages == 0 {
		return MailDuplicateMatch{}, nil
	}

	candidates, err := p.searchDuplicateCandidatesLocked(q)
	if err != nil {
		return MailDuplicateMatch{}, err
	}
	if len(candidates) == 0 {
		return MailDuplicateMatch{}, nil
	}
	buffers, err := collectMailHeaders(p.client.Fetch(candidates, mailIdentityFetchOptions()))
	if err != nil {
		if classified := p.classifyIMAPErrorLocked(err); classified != nil {
			return MailDuplicateMatch{}, classified
		}
		return MailDuplicateMatch{}, fmt.Errorf("imap duplicate check fetch failed: %w", err)
	}

	for _, buf := range buffers {
		if MailDuplicateMatches(q, mailIdentityOf(buf)) {
			return MailDuplicateMatch{Found: true, Mailbox: mbName, UIDValidity: selData.UIDValidity, UID: uint32(buf.UID)}, nil
		}
	}
	return MailDuplicateMatch{}, nil
}

// searchDuplicateCandidatesLocked lets the server narrow the selected folder
// down to the messages that can match q, so that a lookup does not download the
// headers of the whole folder. A server that refuses the search gets the full
// comparison instead.
func (p *IMAPProvider) searchDuplicateCandidatesLocked(q MailDuplicateQuery) (imap.UIDSet, error) {
	var all imap.UIDSet
	all.AddRange(1, 0) // 1:*

	criteria := &imap.SearchCriteria{}
	if id := strings.TrimSpace(q.MessageID); id != "" {
		if strings.ContainsFunc(id, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
			return all, nil
		}
		criteria.Header = []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: id}}
	} else {
		if q.Size <= 1 {
			return all, nil
		}
		// Without a Message-ID only messages of the same size can match.
		criteria.Larger, criteria.Smaller = q.Size-1, q.Size+1
	}

	data, err := p.client.UIDSearch(criteria, nil).Wait()
	if err != nil {
		if classified := p.classifyIMAPErrorLocked(err); classified != nil {
			return nil, classified
		}
		var imapErr *imap.Error
		if errors.As(err, &imapErr) {
			return all, nil
		}
		return nil, fmt.Errorf("imap duplicate search failed: %w", err)
	}
	var found imap.UIDSet
	found.AddNum(data.AllUIDs()...)
	return found, nil
}

// ApplyMailLabels applies Gmail labels to an existing message via
// UID STORE +X-GM-LABELS. User labels are ensured as mailboxes if needed.
func (p *IMAPProvider) ApplyMailLabels(ctx context.Context, mailbox string, uidValidity, uid uint32, labels []string) (applied []string, rejected []string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.beginLocked(ctx)()
	defer func() { err = imapOperationError(ctx, err) }()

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
// disk or setting the \Seen flag. It returns once the server has announced the
// message, so the stream knows its real length (see MailStreamSize).
func (p *IMAPProvider) StreamMailMessage(ctx context.Context, mailbox string, uidValidity, uid uint32) (io.ReadCloser, error) {
	p.mu.Lock()
	end := p.beginLocked(ctx)
	release := func() {
		end()
		p.mu.Unlock()
	}
	if err := p.ensureConnectedLocked(ctx); err != nil {
		release()
		return nil, imapOperationError(ctx, err)
	}

	selData, err := p.client.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		defer release()
		if classified := p.classifyIMAPErrorLocked(err); classified != nil {
			return nil, imapOperationError(ctx, classified)
		}
		return nil, fmt.Errorf("imap examine mailbox failed: %w", err)
	}
	if uidValidity != 0 && selData.UIDValidity != uidValidity {
		release()
		return nil, ErrIMAPUIDValidityChanged
	}

	var seqSet imap.UIDSet
	seqSet.AddNum(imap.UID(uid))
	fetchCmd := p.client.Fetch(seqSet, &imap.FetchOptions{
		UID:         true,
		BodySection: []*imap.FetchItemBodySection{{Peek: true}},
	})

	pr, pw := io.Pipe()
	type announcement struct {
		size int64
		err  error
	}
	announced := make(chan announcement, 1)
	go func() {
		var fetchErr error
		found := false
		for msg := fetchCmd.Next(); msg != nil; msg = fetchCmd.Next() {
			for item := msg.Next(); item != nil; item = msg.Next() {
				bodyData, ok := item.(imapclient.FetchItemDataBodySection)
				if !ok || bodyData.Literal == nil || found {
					continue
				}
				found = true
				announced <- announcement{size: bodyData.Literal.Size()}
				if _, copyErr := io.Copy(pw, bodyData.Literal); copyErr != nil {
					fetchErr = copyErr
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
			fetchErr = imapOperationError(ctx, fetchErr)
		}
		// The reader may cancel ctx as soon as it sees the end of the message. That
		// must not close a session that is no longer in use.
		release()
		if !found {
			if fetchErr == nil {
				fetchErr = ErrNotFound
			}
			announced <- announcement{err: fetchErr}
		}
		_ = pw.CloseWithError(fetchErr)
	}()

	var first announcement
	select {
	case first = <-announced:
	case <-ctx.Done():
		// The operation ends with ctx, which releases the session.
		_ = pr.Close()
		return nil, ctx.Err()
	}
	if first.err != nil {
		return nil, first.err
	}
	return &sizedMailStream{ReadCloser: pr, size: first.size}, nil
}

// AppendMailMessage streams a message into targetFolder with its received date,
// standard flags, and supported custom keywords, then verifies existence and
// stored size on the target.
func (p *IMAPProvider) AppendMailMessage(ctx context.Context, targetFolder string, body io.Reader, size int64, opts MailAppendOptions) (_ MailAppendResult, err error) {
	if err := validateStoragePath(targetFolder); err != nil {
		return MailAppendResult{}, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.beginLocked(ctx)()
	defer func() { err = imapOperationError(ctx, err) }()

	if err := p.ensureConnectedLocked(ctx); err != nil {
		return MailAppendResult{}, err
	}

	mbName, err := p.ensureMailboxLocked(targetFolder)
	if err != nil {
		return MailAppendResult{}, err
	}

	// Check PERMANENTFLAGS via EXAMINE to determine whether custom keywords are supported.
	supportsKeywords := true
	var before imap.SelectData
	if selData, selErr := p.client.Select(mbName, &imap.SelectOptions{ReadOnly: true}).Wait(); selErr == nil {
		before = *selData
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
	var header mailHeaderCapture
	written, err := io.Copy(appendCmd, io.TeeReader(body, &header))
	if err == nil && written != size {
		err = fmt.Errorf("message has %d bytes, but %d were announced: %w", written, size, io.ErrUnexpectedEOF)
	}
	if err != nil {
		// The server still waits for the rest of the announced message and would
		// take the next command for it, so this session cannot be used again.
		// Closing the connection first also lets the pending command end.
		if p.conn != nil {
			_ = p.conn.Close()
		}
		_ = appendCmd.Close()
		p.closeLocked()
		for _, typed := range []error{ErrIMAPRateLimit, ErrIMAPAuth, ErrServerUnreachable} {
			if errors.Is(err, typed) {
				return MailAppendResult{}, err
			}
		}
		if isConnectionFailure(err) {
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
			firstNew := before.UIDNext
			if before.UIDValidity != selData.UIDValidity {
				firstNew = 0
			}
			stored, findErr := p.findAppendedMessageLocked(header.query(size), firstNew, selData.NumMessages)
			if findErr != nil {
				return MailAppendResult{}, findErr
			}
			if stored != nil {
				uid, storedSize = uint32(stored.UID), stored.RFC822Size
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

// findAppendedMessageLocked finds the message that was just stored in the selected
// folder of a server that does not report its UID. Other messages can arrive at
// the same time, so the newest one is not necessarily the right one. firstNew is
// the lowest UID that the message can have, or 0 if the server did not tell.
func (p *IMAPProvider) findAppendedMessageLocked(q MailDuplicateQuery, firstNew imap.UID, numMessages uint32) (*imapclient.FetchMessageBuffer, error) {
	var candidates imap.NumSet
	if firstNew != 0 {
		var added imap.UIDSet
		added.AddRange(firstNew, 0)
		candidates = added
	} else {
		found, err := p.searchDuplicateCandidatesLocked(q)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			// A changed size can hide a message without a Message-ID.
			candidates = imap.SeqSetNum(numMessages)
		} else {
			candidates = found
		}
	}
	messages, err := collectMailHeaders(p.client.Fetch(candidates, mailIdentityFetchOptions()))
	if err != nil {
		if classified := p.classifyIMAPErrorLocked(err); classified != nil {
			return nil, classified
		}
		return nil, fmt.Errorf("imap post-append verification failed: %w", err)
	}
	// "n:*" also returns the last message if all UIDs are lower.
	messages = slices.DeleteFunc(messages, func(msg *imapclient.FetchMessageBuffer) bool { return msg.UID < firstNew })

	var match *imapclient.FetchMessageBuffer
	for _, msg := range messages {
		candidate := mailIdentityOf(msg)
		// The server may have changed the size, so it only decides between copies.
		candidate.Size = q.Size
		if !MailDuplicateMatches(q, candidate) {
			continue
		}
		sameSize := msg.RFC822Size == q.Size
		if match == nil || (sameSize && match.RFC822Size != q.Size) || (sameSize == (match.RFC822Size == q.Size) && msg.UID > match.UID) {
			match = msg
		}
	}
	if match == nil && len(messages) == 1 {
		return messages[0], nil // The server rewrote the header.
	}
	return match, nil
}

// maxMailIdentityBytes limits the few header fields that are kept per message.
const maxMailIdentityBytes = 256 << 10

// collectMailHeaders is FetchCommand.Collect for header fields. Collect keeps as
// many bytes as the server sends, so here the rest of a huge header is dropped.
func collectMailHeaders(cmd *imapclient.FetchCommand) ([]*imapclient.FetchMessageBuffer, error) {
	defer cmd.Close()
	var messages []*imapclient.FetchMessageBuffer
	for msg := cmd.Next(); msg != nil; msg = cmd.Next() {
		buf := &imapclient.FetchMessageBuffer{SeqNum: msg.SeqNum}
		for item := msg.Next(); item != nil; item = msg.Next() {
			switch item := item.(type) {
			case imapclient.FetchItemDataUID:
				buf.UID = item.UID
			case imapclient.FetchItemDataFlags:
				buf.Flags = item.Flags
			case imapclient.FetchItemDataInternalDate:
				buf.InternalDate = item.Time
			case imapclient.FetchItemDataRFC822Size:
				buf.RFC822Size = item.Size
			case imapclient.FetchItemDataBodySection:
				if item.Literal == nil {
					continue
				}
				header, err := io.ReadAll(io.LimitReader(item.Literal, maxMailIdentityBytes))
				if err != nil {
					return messages, err
				}
				buf.BodySection = append(buf.BodySection, imapclient.FetchBodySectionBuffer{Section: item.Section, Bytes: header})
			}
		}
		messages = append(messages, buf)
	}
	return messages, cmd.Close()
}

// mailIdentityFetchOptions requests what MailDuplicateMatches compares.
func mailIdentityFetchOptions() *imap.FetchOptions {
	return &imap.FetchOptions{
		UID:        true,
		RFC822Size: true,
		BodySection: []*imap.FetchItemBodySection{{
			Specifier:    imap.PartSpecifierHeader,
			HeaderFields: []string{"Message-ID", "Date", "From", "Subject"},
			Peek:         true,
		}},
	}
}

func mailIdentityOf(msg *imapclient.FetchMessageBuffer) MailDuplicateQuery {
	var header []byte
	for _, section := range msg.BodySection {
		if len(section.Bytes) > 0 {
			header = section.Bytes
			break
		}
	}
	id, date, from, subject := ParseMailHeaders(header)
	return MailDuplicateQuery{MessageID: id, Date: date, From: from, Subject: subject, Size: msg.RFC822Size}
}

// mailHeaderCapture keeps the header block of a message that is written through
// it, up to maxMailHeaderBytes.
type mailHeaderCapture struct {
	buf  []byte
	done bool
}

func (c *mailHeaderCapture) Write(b []byte) (int, error) {
	if c.done {
		return len(b), nil
	}
	from := max(0, len(c.buf)-3)
	c.buf = append(c.buf, b...)
	for _, blank := range []string{"\r\n\r\n", "\n\n"} {
		if end := bytes.Index(c.buf[from:], []byte(blank)); end >= 0 {
			c.buf = c.buf[:from+end+len(blank)]
			c.done = true
		}
	}
	if len(c.buf) >= maxMailHeaderBytes {
		c.done = true
	}
	return len(b), nil
}

func (c *mailHeaderCapture) query(size int64) MailDuplicateQuery {
	id, date, from, subject := ParseMailHeaders(c.buf)
	return MailDuplicateQuery{MessageID: id, Date: date, From: from, Subject: subject, Size: size}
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
			return imapRateLimitError(lower)
		}
		if imapErr.Type == imap.StatusResponseTypeBye {
			p.closeLocked()
			return ErrServerUnreachable
		}
		if imapErr.Code == imap.ResponseCodeAuthenticationFailed ||
			strings.Contains(lower, "authentication failed") ||
			strings.Contains(lower, "invalid credentials") {
			return ErrIMAPAuth
		}
		return nil
	}
	if isIMAPSessionEnded(err) {
		p.closeLocked()
		return ErrServerUnreachable
	}
	return nil
}

// imapRateLimitError reports a temporary provider limit together with the time
// to wait. Too many open sessions clear up much sooner than a daily limit.
func imapRateLimitError(lowerText string) error {
	delay := DefaultIMAPRateLimitDelay
	if strings.Contains(lowerText, "connections") {
		delay = imapConnectionLimitDelay
	}
	return fmt.Errorf("%w: %w", ErrIMAPRateLimit, &RetryAfterError{After: delay})
}

// isIMAPMessageTooLarge reports a limit on the size of one message. Waiting does
// not help, so it must never count as a rate limit.
func isIMAPMessageTooLarge(code imap.ResponseCode, lowerText string) bool {
	if code == imap.ResponseCodeTooBig {
		return true
	}
	for _, marker := range []string{"message size", "size limit", "maximum size", "message too large", "message too big", "message is too large", "message is too big"} {
		if strings.Contains(lowerText, marker) {
			return true
		}
	}
	return false
}

func isIMAPRateLimitError(code imap.ResponseCode, lowerText string) bool {
	if isIMAPMessageTooLarge(code, lowerText) {
		return false
	}
	if code == imap.ResponseCodeLimit {
		return true
	}
	if code == imap.ResponseCodeOverQuota {
		// Gmail reports an exceeded bandwidth limit with the code of a full mailbox.
		return strings.Contains(lowerText, "bandwidth")
	}
	for _, marker := range []string{
		"bandwidth",
		"rate limit",
		"daily limit",
		"limit exceeded",
		"too many simultaneous",
		"too many connections",
		"maximum number of connections",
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
			return imapRateLimitError(lower)
		}
		if isIMAPMessageTooLarge(imapErr.Code, lower) {
			return ErrIMAPMessageTooLarge
		}
		if imapErr.Code == imap.ResponseCodeTryCreate {
			// The folder was removed since it was last seen. The retry creates it.
			p.layoutKnown, p.knownMailboxes = false, nil
			return errors.New("imap target folder no longer exists")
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
		// The server text may quote the message, so it never leaves this function.
		return ErrIMAPMessageRejected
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
