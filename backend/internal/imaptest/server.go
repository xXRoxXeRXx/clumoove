// Package imaptest provides an in-process IMAP4rev1 test server for storage,
// indexer, processor, backup, restore, and API tests without external services.
package imaptest

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// TLSMode controls how the test server negotiates TLS.
type TLSMode int

const (
	// ModeImplicitTLS serves IMAP over TLS from the first byte (port 993 style).
	ModeImplicitTLS TLSMode = iota
	// ModeStartTLS accepts plain TCP and upgrades via STARTTLS (port 143 style).
	ModeStartTLS
	// ModePlainOnly accepts plain TCP and refuses STARTTLS.
	ModePlainOnly
)

// Mailbox represents a folder in the fake IMAP server.
type Mailbox struct {
	Name        string
	Delimiter   rune
	Attrs       []string
	UIDValidity uint32
	NextUID     uint32
	Messages    []Message
}

// Message represents an email message in a fake IMAP mailbox.
type Message struct {
	UID          uint32
	Flags        []string
	InternalDate time.Time
	Body         []byte
	Labels       []string
}

// Options configures a fake IMAP server instance.
type Options struct {
	TLSMode             TLSMode
	ServerNames         []string
	InvalidCert         bool
	Users               map[string]string
	OAuthTokens         map[string]string
	ValidateOAuth       func(user, token string) bool
	IMAPDisabled        bool
	IMAPDisabledMessage string
	LoginDisabled       bool
	Mailboxes           []Mailbox
	Capabilities        []string
}

// CommandRecord records a single IMAP command received by the server.
type CommandRecord struct {
	Name string
	TLS  bool
}

// Server is an in-process IMAP test server.
type Server struct {
	ln          net.Listener
	tlsConfig   *tls.Config
	certPool    *x509.CertPool
	opts        Options
	closeOnce   sync.Once
	wg          sync.WaitGroup

	mu                     sync.Mutex
	mailboxes              []Mailbox
	oauthTokens            map[string]string
	dropNextCommand        bool
	commands               []CommandRecord
	receivedPlaintextLogin bool
	expiredTokens          map[string]bool
}

// New starts an in-process IMAP server listening on 127.0.0.1:0 and registers
// cleanup with t.
func New(t testing.TB, opts Options) *Server {
	t.Helper()

	names := append([]string{"localhost"}, opts.ServerNames...)
	leafCert, caPool, err := generateTestCerts(names, opts.InvalidCert)
	if err != nil {
		t.Fatalf("imaptest: failed to generate test certificates: %v", err)
	}

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{leafCert},
		MinVersion:   tls.VersionTLS12,
	}

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("imaptest: failed to listen: %v", err)
	}

	ln := rawLn
	if opts.TLSMode == ModeImplicitTLS {
		ln = tls.NewListener(rawLn, tlsCfg)
	}

	mailboxes := make([]Mailbox, len(opts.Mailboxes))
	copy(mailboxes, opts.Mailboxes)
	for i := range mailboxes {
		if mailboxes[i].Delimiter == 0 {
			mailboxes[i].Delimiter = '/'
		}
		if mailboxes[i].UIDValidity == 0 {
			mailboxes[i].UIDValidity = uint32(i + 1)
		}
	}

	oauthTokens := make(map[string]string, len(opts.OAuthTokens))
	for user, token := range opts.OAuthTokens {
		oauthTokens[user] = token
	}

	s := &Server{
		ln:            ln,
		tlsConfig:     tlsCfg,
		certPool:      caPool,
		opts:          opts,
		mailboxes:     mailboxes,
		oauthTokens:   oauthTokens,
		expiredTokens: make(map[string]bool),
	}

	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(s.Close)
	return s
}

// Addr returns the host:port address of the test server.
func (s *Server) Addr() string {
	return s.ln.Addr().String()
}

// Host returns the listener host (127.0.0.1).
func (s *Server) Host() string {
	host, _, _ := net.SplitHostPort(s.Addr())
	return host
}

// Port returns the listener port.
func (s *Server) Port() string {
	_, port, _ := net.SplitHostPort(s.Addr())
	return port
}

// CertPool returns the root CA pool that trusts the server's valid certificate.
// When Options.InvalidCert is true, the server presents a certificate NOT
// signed by this pool.
func (s *Server) CertPool() *x509.CertPool {
	return s.certPool
}

// Commands returns a snapshot of all IMAP commands received so far.
func (s *Server) Commands() []CommandRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]CommandRecord, len(s.commands))
	copy(out, s.commands)
	return out
}

// SetOAuthToken updates the expected XOAUTH2 bearer token for user.
func (s *Server) SetOAuthToken(user, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.oauthTokens == nil {
		s.oauthTokens = map[string]string{}
	}
	s.oauthTokens[user] = token
}

// SetDropNextCommand causes the next authenticated command on any connection to
// send an untagged BYE and close the socket, simulating an expired session.
func (s *Server) SetDropNextCommand(drop bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropNextCommand = drop
}

func (s *Server) consumeDropNextCommand() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dropNextCommand {
		return false
	}
	s.dropNextCommand = false
	return true
}

func (s *Server) checkOAuthToken(user, token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	expected, ok := s.oauthTokens[user]
	return ok && expected != "" && expected == token
}

func (s *Server) hasOAuthTokens() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.oauthTokens) > 0
}

// ReceivedPlaintextLogin reports whether any LOGIN or AUTHENTICATE command was
// received before TLS was established.
func (s *Server) ReceivedPlaintextLogin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.receivedPlaintextLogin
}

// Close shuts down the listener and waits for active connections to exit.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		_ = s.ln.Close()
		s.wg.Wait()
	})
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer c.Close()
			s.serveConn(c)
		}(conn)
	}
}

// ExpireToken marks an OAuth access token as expired. Any active session that
// authenticated with this token is terminated on its next command, and future
// AUTHENTICATE XOAUTH2 attempts using it are rejected.
func (s *Server) ExpireToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expiredTokens[token] = true
}

func (s *Server) isTokenExpired(token string) bool {
	if token == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.expiredTokens[token]
}

func (s *Server) validateOAuth(user, token string) bool {
	if s.isTokenExpired(token) {
		return false
	}
	if s.opts.ValidateOAuth != nil {
		return s.opts.ValidateOAuth(user, token)
	}
	return s.checkOAuthToken(user, token)
}

func (s *Server) capabilities(isTLS bool) string {
	caps := []string{"IMAP4rev1"}
	if s.opts.TLSMode == ModeStartTLS && !isTLS {
		caps = append(caps, "STARTTLS", "LOGINDISABLED")
	} else {
		if s.opts.LoginDisabled {
			caps = append(caps, "LOGINDISABLED")
		} else {
			caps = append(caps, "AUTH=PLAIN")
		}
		if len(s.opts.OAuthTokens) > 0 || s.opts.ValidateOAuth != nil {
			caps = append(caps, "AUTH=XOAUTH2", "SASL-IR")
		}
	}
	if isTLS && s.hasOAuthTokens() {
		caps = append(caps, "AUTH=XOAUTH2", "SASL-IR")
	}
	caps = append(caps, s.opts.Capabilities...)
	return strings.Join(caps, " ")
}

func (s *Server) recordCommand(name string, isTLS bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	upper := strings.ToUpper(name)
	s.commands = append(s.commands, CommandRecord{Name: upper, TLS: isTLS})
	if !isTLS && (upper == "LOGIN" || upper == "AUTHENTICATE") {
		s.receivedPlaintextLogin = true
	}
}

func (s *Server) serveConn(conn net.Conn) {
	isTLS := s.opts.TLSMode == ModeImplicitTLS
	if isTLS {
		if tc, ok := conn.(*tls.Conn); ok {
			if err := tc.Handshake(); err != nil {
				return
			}
		}
	}

	br := bufio.NewReader(conn)
	bw := bufio.NewWriter(conn)

	writeLine := func(line string) error {
		if _, err := bw.WriteString(line + "\r\n"); err != nil {
			return err
		}
		return bw.Flush()
	}

	if err := writeLine(fmt.Sprintf("* OK [CAPABILITY %s] imaptest ready", s.capabilities(isTLS))); err != nil {
		return
	}

	authenticated := false
	sessionToken := ""

	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}

		tag, cmd, rest := splitCommand(line)
		if tag == "" || cmd == "" {
			_ = writeLine("* BAD malformed command")
			continue
		}

		upperCmd := strings.ToUpper(cmd)
		s.recordCommand(upperCmd, isTLS)

		if authenticated && sessionToken != "" && s.isTokenExpired(sessionToken) && upperCmd != "LOGOUT" {
			_ = writeLine("* BYE [ALERT] Access token expired")
			return
		}

		switch upperCmd {
		case "CAPABILITY":
			_ = writeLine("* CAPABILITY " + s.capabilities(isTLS))
			_ = writeLine(tag + " OK CAPABILITY completed")

		case "NOOP":
			_ = writeLine(tag + " OK NOOP completed")

		case "LOGOUT":
			_ = writeLine("* BYE imaptest logging out")
			_ = writeLine(tag + " OK LOGOUT completed")
			return

		case "STARTTLS":
			if s.opts.TLSMode != ModeStartTLS || isTLS {
				_ = writeLine(tag + " NO STARTTLS not available")
				continue
			}
			if err := writeLine(tag + " OK Begin TLS negotiation now"); err != nil {
				return
			}
			tlsConn := tls.Server(conn, s.tlsConfig)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			br = bufio.NewReader(conn)
			bw = bufio.NewWriter(conn)
			isTLS = true

		case "LOGIN":
			args, parseErr := parseIMAPArgs(br, bw, rest)
			if parseErr != nil || len(args) < 2 {
				_ = writeLine(tag + " BAD LOGIN requires username and password")
				continue
			}
			if s.opts.LoginDisabled {
				_ = writeLine(tag + " NO [ALERT] LOGIN is disabled")
				continue
			}
			if s.opts.IMAPDisabled {
				msg := s.opts.IMAPDisabledMessage
				if msg == "" {
					msg = "IMAP access is disabled for this account"
				}
				_ = writeLine(tag + " NO [ALERT] " + msg)
				continue
			}
			username, password := args[0], args[1]
			expected, ok := s.opts.Users[username]
			if !ok || expected != password {
				_ = writeLine(tag + " NO [AUTHENTICATIONFAILED] Invalid credentials")
				continue
			}
			authenticated = true
			_ = writeLine(tag + " OK [CAPABILITY " + s.capabilities(isTLS) + "] LOGIN completed")

		case "AUTHENTICATE":
			fields := strings.Fields(rest)
			if len(fields) == 0 || !strings.EqualFold(fields[0], "XOAUTH2") {
				_ = writeLine(tag + " NO unsupported SASL mechanism")
				continue
			}
			var encoded string
			if len(fields) >= 2 {
				encoded = fields[1]
			} else {
				if err := writeLine("+ "); err != nil {
					return
				}
				respLine, readErr := br.ReadString('\n')
				if readErr != nil {
					return
				}
				encoded = strings.TrimSpace(respLine)
			}
			if s.opts.IMAPDisabled {
				msg := s.opts.IMAPDisabledMessage
				if msg == "" {
					msg = "IMAP access is disabled for this account"
				}
				_ = writeLine(tag + " NO " + msg)
				continue
			}
			user, token, ok := parseXOAUTH2Payload(encoded)
			if !ok || !s.validateOAuth(user, token) {
				errPayload := base64.StdEncoding.EncodeToString([]byte(`{"status":"401","schemes":"Bearer"}`))
				if err := writeLine("+ " + errPayload); err != nil {
					return
				}
				if _, readErr := br.ReadString('\n'); readErr != nil {
					return
				}
				_ = writeLine(tag + " NO [AUTHENTICATIONFAILED] AUTHENTICATE failed.")
				continue
			}
			authenticated = true
			sessionToken = token
			_ = writeLine(tag + " OK [CAPABILITY " + s.capabilities(isTLS) + "] AUTHENTICATE completed")

		case "LIST":
			if !authenticated {
				_ = writeLine(tag + " NO Not authenticated")
				continue
			}
			if s.consumeDropNextCommand() {
				_ = writeLine("* BYE Session expired")
				return
			}
			s.mu.Lock()
			mbs := make([]Mailbox, len(s.mailboxes))
			copy(mbs, s.mailboxes)
			s.mu.Unlock()

			for _, mb := range mbs {
				attrs := strings.Join(mb.Attrs, " ")
				delim := "NIL"
				if mb.Delimiter != 0 {
					delim = fmt.Sprintf("%q", string(mb.Delimiter))
				}
				encodedName := EncodeModifiedUTF7(mb.Name)
				_ = writeLine(fmt.Sprintf("* LIST (%s) %s %s", attrs, delim, quoteIMAPString(encodedName)))
			}
			_ = writeLine(tag + " OK LIST completed")

		default:
			_ = writeLine(tag + " BAD command not implemented")
		}
	}
}

func parseXOAUTH2Payload(encoded string) (user, token string, ok bool) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", "", false
	}
	parts := strings.Split(string(raw), "\x01")
	for _, part := range parts {
		if strings.HasPrefix(part, "user=") {
			user = strings.TrimPrefix(part, "user=")
		} else if strings.HasPrefix(part, "auth=Bearer ") {
			token = strings.TrimPrefix(part, "auth=Bearer ")
		}
	}
	return user, token, user != "" && token != ""
}

func splitCommand(line string) (tag, cmd, rest string) {
	i := strings.IndexByte(line, ' ')
	if i < 0 {
		return "", "", ""
	}
	tag = line[:i]
	rem := strings.TrimLeft(line[i+1:], " ")
	j := strings.IndexByte(rem, ' ')
	if j < 0 {
		return tag, rem, ""
	}
	return tag, rem[:j], strings.TrimLeft(rem[j+1:], " ")
}

func quoteIMAPString(s string) string {
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

// parseIMAPArgs parses atoms, quoted strings, and synchronizing/non-synchronizing literals.
func parseIMAPArgs(br *bufio.Reader, bw *bufio.Writer, rest string) ([]string, error) {
	var args []string
	cur := rest
	for {
		cur = strings.TrimLeft(cur, " ")
		if cur == "" {
			return args, nil
		}
		if cur[0] == '"' {
			var b strings.Builder
			i := 1
			for i < len(cur) {
				if cur[i] == '\\' && i+1 < len(cur) {
					b.WriteByte(cur[i+1])
					i += 2
					continue
				}
				if cur[i] == '"' {
					i++
					break
				}
				b.WriteByte(cur[i])
				i++
			}
			args = append(args, b.String())
			cur = cur[i:]
			continue
		}
		if cur[0] == '{' {
			end := strings.IndexByte(cur, '}')
			if end < 0 {
				return nil, fmt.Errorf("malformed literal")
			}
			spec := cur[1:end]
			nonSync := strings.HasSuffix(spec, "+")
			spec = strings.TrimSuffix(spec, "+")
			var n int
			if _, err := fmt.Sscanf(spec, "%d", &n); err != nil || n < 0 {
				return nil, fmt.Errorf("invalid literal length")
			}
			if !nonSync {
				if _, err := bw.WriteString("+ Ready for literal data\r\n"); err != nil {
					return nil, err
				}
				if err := bw.Flush(); err != nil {
					return nil, err
				}
			}
			buf := make([]byte, n)
			if _, err := io.ReadFull(br, buf); err != nil {
				return nil, err
			}
			args = append(args, string(buf))
			nextLine, err := br.ReadString('\n')
			if err != nil {
				return nil, err
			}
			cur = strings.TrimRight(nextLine, "\r\n")
			continue
		}
		i := strings.IndexByte(cur, ' ')
		if i < 0 {
			args = append(args, cur)
			return args, nil
		}
		args = append(args, cur[:i])
		cur = cur[i+1:]
	}
}

func generateTestCerts(dnsNames []string, invalidCert bool) (tls.Certificate, *x509.CertPool, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "imaptest-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	// Sign leaf with either the trusted CA or a separate untrusted CA.
	signerCert := caCert
	signerKey := caKey
	if invalidCert {
		otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return tls.Certificate{}, nil, err
		}
		otherTmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(99),
			Subject:               pkix.Name{CommonName: "untrusted-ca"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(24 * time.Hour),
			KeyUsage:              x509.KeyUsageCertSign,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		otherDER, err := x509.CreateCertificate(rand.Reader, otherTmpl, otherTmpl, &otherKey.PublicKey, otherKey)
		if err != nil {
			return tls.Certificate{}, nil, err
		}
		signerCert, err = x509.ParseCertificate(otherDER)
		if err != nil {
			return tls.Certificate{}, nil, err
		}
		signerKey = otherKey
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "imaptest-server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, signerCert, &leafKey.PublicKey, signerKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}

	return tls.Certificate{
		Certificate: [][]byte{leafDER},
		PrivateKey:  leafKey,
	}, pool, nil
}
