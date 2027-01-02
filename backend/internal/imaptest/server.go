// Package imaptest provides an in-process IMAP4rev1 test server for storage,
// indexer, processor, backup, restore, and API tests without external services.
package imaptest

import (
	"bufio"
	"bytes"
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
	"strconv"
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
	GmailMsgID   uint64
	Flags        []string
	InternalDate time.Time
	Body         []byte
	Labels       []string
}

// Options configures a fake IMAP server instance.
type Options struct {
	TLSMode               TLSMode
	ServerNames           []string
	InvalidCert           bool
	Users                 map[string]string
	OAuthTokens           map[string]string
	ValidateOAuth         func(user, token string) bool
	IMAPDisabled          bool
	IMAPDisabledMessage   string
	LoginDisabled         bool
	Mailboxes             []Mailbox
	Capabilities          []string
	DefaultDelimiter      rune
	NoKeywords            bool
	MailboxFull           bool
	RateLimited           bool
	RateLimitMessage      string
	GmailExtensions       bool
	DisallowedGmailLabels []string
	RejectMessageFunc     func(mailbox string, body []byte) (reject bool, reason string)
	RewriteBodyFunc       func(mailbox string, body []byte) []byte
	FailAfterAppend       func(mailbox string, uid uint32)
	// LoginRefusal is the tagged NO text for every sign-in attempt, for example
	// "[ALERT] Too many simultaneous connections.".
	LoginRefusal string
	// ListedSizeFunc returns the RFC822.SIZE reported for a body. Some servers
	// report another size than the one they deliver.
	ListedSizeFunc func(body []byte) int
	// NamespacePrefix is the personal namespace prefix. When set, folders can only
	// be created below it.
	NamespacePrefix string
	// NoUIDPlus hides the UIDPLUS capability and the UID of appended messages.
	NoUIDPlus bool
	// HangOn is a command, such as "LIST", that the server never answers.
	HangOn string
	// RefuseSearch rejects every UID SEARCH.
	RefuseSearch bool
}

// CommandRecord records a single IMAP command received by the server.
type CommandRecord struct {
	Name     string
	TLS      bool
	Mutating bool
}

// Server is an in-process IMAP test server.
type Server struct {
	ln        net.Listener
	tlsConfig *tls.Config
	certPool  *x509.CertPool
	opts      Options
	closeOnce sync.Once
	wg        sync.WaitGroup

	mu                     sync.Mutex
	mailboxes              []Mailbox
	oauthTokens            map[string]string
	dropNextCommand        bool
	rateLimited            bool
	rateLimitMessage       string
	commands               []CommandRecord
	bodyFetchCount         int
	receivedPlaintextLogin bool
	nextUIDValidity        uint32
	nextGmailMsgID         uint64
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
	var maxUIDVal uint32
	var maxGmailMsgID uint64
	for i := range mailboxes {
		if mailboxes[i].Delimiter == 0 {
			if opts.DefaultDelimiter != 0 {
				mailboxes[i].Delimiter = opts.DefaultDelimiter
			} else {
				mailboxes[i].Delimiter = '/'
			}
		}
		if mailboxes[i].UIDValidity == 0 {
			mailboxes[i].UIDValidity = uint32(i + 1)
		}
		if mailboxes[i].UIDValidity > maxUIDVal {
			maxUIDVal = mailboxes[i].UIDValidity
		}
		msgs := make([]Message, len(mailboxes[i].Messages))
		copy(msgs, mailboxes[i].Messages)
		var maxUID uint32
		for j := range msgs {
			if msgs[j].UID == 0 {
				msgs[j].UID = uint32(j + 1)
			}
			if msgs[j].UID > maxUID {
				maxUID = msgs[j].UID
			}
			if msgs[j].GmailMsgID > maxGmailMsgID {
				maxGmailMsgID = msgs[j].GmailMsgID
			}
			if msgs[j].InternalDate.IsZero() {
				msgs[j].InternalDate = time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
			}
		}
		mailboxes[i].Messages = msgs
		if mailboxes[i].NextUID <= maxUID {
			mailboxes[i].NextUID = maxUID + 1
		}
	}
	if maxGmailMsgID == 0 {
		maxGmailMsgID = 1000
	}

	oauthTokens := make(map[string]string, len(opts.OAuthTokens))
	for user, token := range opts.OAuthTokens {
		oauthTokens[user] = token
	}

	s := &Server{
		ln:               ln,
		tlsConfig:        tlsCfg,
		certPool:         caPool,
		opts:             opts,
		mailboxes:        mailboxes,
		oauthTokens:      oauthTokens,
		nextUIDValidity:  maxUIDVal + 1,
		nextGmailMsgID:   maxGmailMsgID + 1,
		expiredTokens:    make(map[string]bool),
		rateLimited:      opts.RateLimited,
		rateLimitMessage: opts.RateLimitMessage,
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

// SetRateLimit toggles a simulated provider rate/bandwidth limit on FETCH and
// APPEND commands. When message is empty, a default Gmail-style [LIMIT]
// bandwidth limit response is sent.
func (s *Server) SetRateLimit(limited bool, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rateLimited = limited
	s.rateLimitMessage = message
}

func (s *Server) currentRateLimit() (bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.rateLimited {
		return false, ""
	}
	if strings.TrimSpace(s.rateLimitMessage) != "" {
		return true, s.rateLimitMessage
	}
	return true, "[LIMIT] Bandwidth limits exceeded, try again later"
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

// HasMutatingCommands reports whether the server received any state-changing
// IMAP command (SELECT, STORE, COPY, MOVE, EXPUNGE, CREATE, DELETE, RENAME,
// APPEND, SUBSCRIBE, UNSUBSCRIBE, or non-PEEK FETCH).
func (s *Server) HasMutatingCommands() bool {
	return len(s.MutatingCommands()) > 0
}

// MutatingCommands returns the names of all state-changing commands received.
func (s *Server) MutatingCommands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range s.commands {
		if c.Mutating {
			out = append(out, c.Name)
		}
	}
	return out
}

// GetMailbox returns a snapshot copy of the named mailbox if it exists.
func (s *Server) GetMailbox(name string) (Mailbox, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.findMailboxLocked(name)
	if idx < 0 {
		return Mailbox{}, false
	}
	mb := s.mailboxes[idx]
	mb.Messages = append([]Message(nil), mb.Messages...)
	mb.Attrs = append([]string(nil), mb.Attrs...)
	return mb, true
}

// Mailboxes returns a snapshot copy of all mailboxes on the server.
func (s *Server) Mailboxes() []Mailbox {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Mailbox, len(s.mailboxes))
	for i, mb := range s.mailboxes {
		mb.Messages = append([]Message(nil), mb.Messages...)
		mb.Attrs = append([]string(nil), mb.Attrs...)
		out[i] = mb
	}
	return out
}

// SetUIDValidity updates the UIDVALIDITY of a mailbox (e.g. to simulate a server rebuild).
func (s *Server) SetUIDValidity(name string, uidValidity uint32) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.findMailboxLocked(name)
	if idx < 0 {
		return false
	}
	s.mailboxes[idx].UIDValidity = uidValidity
	return true
}

// AddMessage appends a message directly to the named mailbox for test setup.
func (s *Server) AddMessage(mailbox string, msg Message) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.findMailboxLocked(mailbox)
	if idx < 0 {
		return 0
	}
	mb := &s.mailboxes[idx]
	if msg.UID == 0 {
		msg.UID = mb.NextUID
	}
	if msg.UID >= mb.NextUID {
		mb.NextUID = msg.UID + 1
	}
	if msg.InternalDate.IsZero() {
		msg.InternalDate = time.Now().UTC()
	}
	mb.Messages = append(mb.Messages, msg)
	return msg.UID
}

// AddMailbox registers a new mailbox on the running test server (e.g. to
// simulate folders created between backup runs).
func (s *Server) AddMailbox(mb Mailbox) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mb.Delimiter == 0 {
		if s.opts.DefaultDelimiter != 0 {
			mb.Delimiter = s.opts.DefaultDelimiter
		} else {
			mb.Delimiter = '/'
		}
	}
	if mb.UIDValidity == 0 {
		mb.UIDValidity = s.nextUIDValidity
		s.nextUIDValidity++
	} else if mb.UIDValidity >= s.nextUIDValidity {
		s.nextUIDValidity = mb.UIDValidity + 1
	}
	msgs := make([]Message, len(mb.Messages))
	copy(msgs, mb.Messages)
	var maxUID uint32
	for i := range msgs {
		if msgs[i].UID == 0 {
			msgs[i].UID = uint32(i + 1)
		}
		if msgs[i].UID > maxUID {
			maxUID = msgs[i].UID
		}
		if msgs[i].InternalDate.IsZero() {
			msgs[i].InternalDate = time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
		}
	}
	mb.Messages = msgs
	if mb.NextUID <= maxUID {
		mb.NextUID = maxUID + 1
	}
	s.mailboxes = append(s.mailboxes, mb)
}

// SetMessageFlags replaces the flags/keywords of a message in mailbox for test setup.
func (s *Server) SetMessageFlags(mailbox string, uid uint32, flags []string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.findMailboxLocked(mailbox)
	if idx < 0 {
		return false
	}
	mb := &s.mailboxes[idx]
	for i := range mb.Messages {
		if mb.Messages[i].UID == uid {
			mb.Messages[i].Flags = append([]string(nil), flags...)
			return true
		}
	}
	return false
}

// BodyFetchCount returns how many full message body fetches (BODY[] / BODY.PEEK[])
// the server has served.
func (s *Server) BodyFetchCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodyFetchCount
}

// ResetBodyFetchCount resets the full message body fetch counter to zero.
func (s *Server) ResetBodyFetchCount() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bodyFetchCount = 0
}
func (s *Server) findMailboxLocked(name string) int {
	for i, mb := range s.mailboxes {
		if strings.EqualFold(name, "INBOX") && strings.EqualFold(mb.Name, "INBOX") {
			return i
		}
		if mb.Name == name {
			return i
		}
	}
	return -1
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
	caps := []string{"IMAP4rev1", "LITERAL+"}
	if !s.opts.NoUIDPlus {
		caps = append(caps, "UIDPLUS")
	}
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
	if s.opts.GmailExtensions {
		caps = append(caps, "X-GM-EXT-1")
	}
	if s.opts.NamespacePrefix != "" {
		caps = append(caps, "NAMESPACE")
	}
	caps = append(caps, s.opts.Capabilities...)
	return strings.Join(caps, " ")
}

func (s *Server) recordCommand(name string, isTLS, mutating bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	upper := strings.ToUpper(name)
	s.commands = append(s.commands, CommandRecord{Name: upper, TLS: isTLS, Mutating: mutating})
	if !isTLS && (upper == "LOGIN" || upper == "AUTHENTICATE") {
		s.receivedPlaintextLogin = true
	}
}

func isMutatingCommand(upperCmd string) bool {
	switch upperCmd {
	case "SELECT", "STORE", "COPY", "MOVE", "EXPUNGE", "CREATE", "DELETE", "RENAME", "APPEND", "SUBSCRIBE", "UNSUBSCRIBE":
		return true
	default:
		return false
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
	selectedMailbox := ""
	selectedReadOnly := false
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
		mutating := isMutatingCommand(upperCmd)
		if upperCmd == "UID" {
			subCmd, _ := splitFirstWord(rest)
			upperSub := strings.ToUpper(subCmd)
			if isMutatingCommand(upperSub) {
				mutating = true
			}
			if upperSub == "FETCH" && fetchIsNonPeek(rest) {
				mutating = true
			}
		} else if upperCmd == "FETCH" && fetchIsNonPeek(rest) {
			mutating = true
		}
		s.recordCommand(upperCmd, isTLS, mutating)

		if s.opts.HangOn != "" && strings.HasPrefix(strings.ToUpper(cmd+" "+rest), s.opts.HangOn) {
			_, _ = io.Copy(io.Discard, br) // Until the client closes the connection.
			return
		}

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
			if s.opts.LoginRefusal != "" {
				_ = writeLine(tag + " NO " + s.opts.LoginRefusal)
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

		case "NAMESPACE":
			delim := s.opts.DefaultDelimiter
			if delim == 0 {
				delim = '/'
			}
			_ = writeLine(fmt.Sprintf("* NAMESPACE ((%s %q)) NIL NIL", quoteIMAPString(s.opts.NamespacePrefix), string(delim)))
			_ = writeLine(tag + " OK NAMESPACE completed")

		case "STATUS":
			if !authenticated {
				_ = writeLine(tag + " NO Not authenticated")
				continue
			}
			args, parseErr := parseIMAPArgs(br, bw, rest)
			if parseErr != nil || len(args) < 1 {
				_ = writeLine(tag + " BAD STATUS requires mailbox name")
				continue
			}
			mb, ok := s.GetMailbox(DecodeModifiedUTF7(args[0]))
			if !ok {
				_ = writeLine(tag + " NO Mailbox does not exist")
				continue
			}
			total := 0
			for _, msg := range mb.Messages {
				total += s.listedSize(msg.Body)
			}
			_ = writeLine(fmt.Sprintf("* STATUS %s (SIZE %d)", quoteIMAPString(args[0]), total))
			_ = writeLine(tag + " OK STATUS completed")

		case "EXAMINE", "SELECT":
			if !authenticated {
				_ = writeLine(tag + " NO Not authenticated")
				continue
			}
			args, parseErr := parseIMAPArgs(br, bw, rest)
			if parseErr != nil || len(args) < 1 {
				_ = writeLine(tag + " BAD mailbox name required")
				continue
			}
			mbName := DecodeModifiedUTF7(args[0])
			s.mu.Lock()
			idx := s.findMailboxLocked(mbName)
			var mb Mailbox
			if idx >= 0 {
				mb = s.mailboxes[idx]
			}
			s.mu.Unlock()
			if idx < 0 {
				_ = writeLine(tag + " NO Mailbox does not exist")
				continue
			}
			selectedMailbox = mb.Name
			selectedReadOnly = upperCmd == "EXAMINE"
			permFlags := `\Answered \Flagged \Deleted \Seen \Draft \*`
			if s.opts.NoKeywords {
				permFlags = `\Answered \Flagged \Deleted \Seen \Draft`
			}
			_ = writeLine(fmt.Sprintf("* %d EXISTS", len(mb.Messages)))
			_ = writeLine(`* FLAGS (\Answered \Flagged \Deleted \Seen \Draft)`)
			_ = writeLine(fmt.Sprintf("* OK [PERMANENTFLAGS (%s)] Flags permitted", permFlags))
			_ = writeLine(fmt.Sprintf("* OK [UIDVALIDITY %d] UIDs valid", mb.UIDValidity))
			_ = writeLine(fmt.Sprintf("* OK [UIDNEXT %d] Predicted next UID", mb.NextUID))
			if selectedReadOnly {
				_ = writeLine(tag + " OK [READ-ONLY] EXAMINE completed")
			} else {
				_ = writeLine(tag + " OK [READ-WRITE] SELECT completed")
			}

		case "CREATE":
			if !authenticated {
				_ = writeLine(tag + " NO Not authenticated")
				continue
			}
			args, parseErr := parseIMAPArgs(br, bw, rest)
			if parseErr != nil || len(args) < 1 {
				_ = writeLine(tag + " BAD CREATE requires mailbox name")
				continue
			}
			mbName := DecodeModifiedUTF7(args[0])
			if prefix := s.opts.NamespacePrefix; prefix != "" && !strings.HasPrefix(mbName, prefix) {
				_ = writeLine(tag + " NO Client tried to access nonexistent namespace")
				continue
			}
			s.mu.Lock()
			if s.findMailboxLocked(mbName) >= 0 {
				s.mu.Unlock()
				_ = writeLine(tag + " NO [ALREADYEXISTS] Mailbox already exists")
				continue
			}
			delim := s.opts.DefaultDelimiter
			if delim == 0 {
				delim = '/'
				if len(s.mailboxes) > 0 && s.mailboxes[0].Delimiter != 0 {
					delim = s.mailboxes[0].Delimiter
				}
			}
			uidVal := s.nextUIDValidity
			s.nextUIDValidity++
			s.mailboxes = append(s.mailboxes, Mailbox{
				Name:        mbName,
				Delimiter:   delim,
				UIDValidity: uidVal,
				NextUID:     1,
			})
			s.mu.Unlock()
			_ = writeLine(tag + " OK CREATE completed")

		case "UID":
			if !authenticated {
				_ = writeLine(tag + " NO Not authenticated")
				continue
			}
			subCmd, subRest := splitFirstWord(rest)
			switch strings.ToUpper(subCmd) {
			case "FETCH":
				if selectedMailbox == "" {
					_ = writeLine(tag + " BAD No mailbox selected")
					continue
				}
				if limited, msg := s.currentRateLimit(); limited {
					_ = writeLine(tag + " NO " + msg)
					continue
				}
				seqSet, itemsStr := splitFirstWord(subRest)
				nonPeek := fetchIsNonPeek(itemsStr)
				s.mu.Lock()
				idx := s.findMailboxLocked(selectedMailbox)
				var msgs []Message
				if idx >= 0 {
					msgs = append([]Message(nil), s.mailboxes[idx].Messages...)
					if nonPeek && !selectedReadOnly {
						for i := range s.mailboxes[idx].Messages {
							if uidInSet(s.mailboxes[idx].Messages[i].UID, seqSet) {
								if !hasFlag(s.mailboxes[idx].Messages[i].Flags, `\Seen`) {
									s.mailboxes[idx].Messages[i].Flags = append(s.mailboxes[idx].Messages[i].Flags, `\Seen`)
								}
							}
						}
						msgs = append([]Message(nil), s.mailboxes[idx].Messages...)
					}
				}
				s.mu.Unlock()
				for i, msg := range msgs {
					if !uidInSet(msg.UID, seqSet) {
						continue
					}
					if err := s.writeFetchResponse(bw, i+1, msg, itemsStr); err != nil {
						return
					}
				}
				_ = writeLine(tag + " OK UID FETCH completed")
			case "SEARCH":
				if selectedMailbox == "" {
					_ = writeLine(tag + " BAD No mailbox selected")
					continue
				}
				if s.opts.RefuseSearch {
					_ = writeLine(tag + " NO SEARCH not available")
					continue
				}
				args, parseErr := parseIMAPArgs(br, bw, subRest)
				if parseErr != nil {
					_ = writeLine(tag + " BAD malformed SEARCH")
					continue
				}
				mb, _ := s.GetMailbox(selectedMailbox)
				var uids []string
				for _, msg := range mb.Messages {
					matched, known := s.matchesSearch(msg, args)
					if !known {
						parseErr = fmt.Errorf("unsupported criteria")
						break
					}
					if matched {
						uids = append(uids, strconv.FormatUint(uint64(msg.UID), 10))
					}
				}
				if parseErr != nil {
					_ = writeLine(tag + " BAD unsupported SEARCH criteria")
					continue
				}
				_ = writeLine(strings.TrimRight("* SEARCH "+strings.Join(uids, " "), " "))
				_ = writeLine(tag + " OK UID SEARCH completed")
			case "STORE":
				if selectedMailbox == "" {
					_ = writeLine(tag + " BAD No mailbox selected")
					continue
				}
				if selectedReadOnly {
					_ = writeLine(tag + " NO Mailbox is read-only")
					continue
				}
				seqSet, storeRest := splitFirstWord(subRest)
				itemName, valRest := splitFirstWord(storeRest)
				upperItem := strings.ToUpper(itemName)
				if !s.opts.GmailExtensions || !strings.Contains(upperItem, "X-GM-LABELS") {
					_ = writeLine(tag + " BAD UID STORE item not supported")
					continue
				}
				labels, parseErr := parseGmailLabelList(valRest)
				if parseErr != nil {
					_ = writeLine(tag + " BAD malformed X-GM-LABELS list")
					continue
				}
				if s.hasDisallowedGmailLabel(labels) {
					_ = writeLine(tag + " NO [CANNOT] Gmail label not allowed")
					continue
				}
				s.mu.Lock()
				updated := s.applyGmailLabelsLocked(selectedMailbox, seqSet, upperItem, labels)
				s.mu.Unlock()
				if !strings.HasSuffix(upperItem, ".SILENT") {
					for _, u := range updated {
						_ = writeLine(fmt.Sprintf("* %d FETCH (UID %d X-GM-LABELS (%s))", u.seqNum, u.uid, formatGmailLabels(u.labels)))
					}
				}
				_ = writeLine(tag + " OK UID STORE completed")
			default:
				_ = writeLine(tag + " BAD UID subcommand not implemented")
			}

		case "APPEND":
			if !authenticated {
				_ = writeLine(tag + " NO Not authenticated")
				continue
			}
			mbName, flags, internalDate, body, parseErr := parseAppendCommand(br, bw, rest)
			if parseErr != nil {
				_ = writeLine(tag + " BAD malformed APPEND: " + parseErr.Error())
				continue
			}
			mbName = DecodeModifiedUTF7(mbName)
			if limited, msg := s.currentRateLimit(); limited {
				_ = writeLine(tag + " NO " + msg)
				continue
			}
			if s.opts.MailboxFull {
				_ = writeLine(tag + " NO [OVERQUOTA] Mailbox is full")
				continue
			}
			if s.opts.RejectMessageFunc != nil {
				if reject, reason := s.opts.RejectMessageFunc(mbName, body); reject {
					if reason == "" {
						reason = "Message rejected"
					}
					_ = writeLine(tag + " NO [TOOBIG] " + reason)
					continue
				}
			}
			if s.opts.NoKeywords {
				var filtered []string
				for _, f := range flags {
					if strings.HasPrefix(f, `\`) {
						filtered = append(filtered, f)
					}
				}
				flags = filtered
			}
			if s.opts.RewriteBodyFunc != nil {
				body = s.opts.RewriteBodyFunc(mbName, body)
			}
			if internalDate.IsZero() {
				internalDate = time.Now().UTC()
			}
			s.mu.Lock()
			idx := s.findMailboxLocked(mbName)
			if idx < 0 {
				s.mu.Unlock()
				_ = writeLine(tag + " NO [TRYCREATE] Mailbox does not exist")
				continue
			}
			mb := &s.mailboxes[idx]
			uid := mb.NextUID
			mb.NextUID++
			newMsg := Message{
				UID:          uid,
				Flags:        flags,
				InternalDate: internalDate,
				Body:         body,
			}
			if s.opts.GmailExtensions {
				newMsg.GmailMsgID = s.nextGmailMsgID
				s.nextGmailMsgID++
				if lbl := gmailLabelForMailbox(*mb); lbl != "" {
					newMsg.Labels = append(newMsg.Labels, lbl)
				}
				if hasFlag(flags, `\Flagged`) && !containsGmailLabel(newMsg.Labels, `\Starred`) {
					newMsg.Labels = append(newMsg.Labels, `\Starred`)
				}
			}
			mb.Messages = append(mb.Messages, newMsg)
			if s.opts.GmailExtensions {
				s.linkGmailMessageToAllMailLocked(idx, newMsg)
			}
			uidVal := mb.UIDValidity
			s.mu.Unlock()
			if s.opts.FailAfterAppend != nil {
				s.opts.FailAfterAppend(mbName, uid)
			}
			if s.opts.NoUIDPlus {
				_ = writeLine(tag + " OK APPEND completed")
				continue
			}
			_ = writeLine(fmt.Sprintf("%s OK [APPENDUID %d %d] APPEND completed", tag, uidVal, uid))

		default:
			_ = writeLine(tag + " BAD command not implemented")
		}
	}
}

func (s *Server) listedSize(body []byte) int {
	if s.opts.ListedSizeFunc != nil {
		return s.opts.ListedSizeFunc(body)
	}
	return len(body)
}

// matchesSearch evaluates the HEADER, LARGER, and SMALLER criteria. known is
// false for all others.
func (s *Server) matchesSearch(msg Message, args []string) (matched, known bool) {
	matched = true
	for i := 0; i < len(args); {
		switch key := strings.ToUpper(args[i]); {
		case key == "CHARSET" && i+1 < len(args):
			i += 2
		case key == "HEADER" && i+2 < len(args):
			hdr := string(filterHeaders(msg.Body, []string{args[i+1]}))
			_, value, _ := strings.Cut(hdr, ":")
			if !strings.Contains(strings.ToLower(value), strings.ToLower(args[i+2])) {
				matched = false
			}
			i += 3
		case (key == "LARGER" || key == "SMALLER") && i+1 < len(args):
			limit, err := strconv.Atoi(args[i+1])
			if err != nil {
				return false, false
			}
			size := s.listedSize(msg.Body)
			if (key == "LARGER" && size <= limit) || (key == "SMALLER" && size >= limit) {
				matched = false
			}
			i += 2
		default:
			return false, false
		}
	}
	return matched, true
}

func splitFirstWord(s string) (string, string) {
	s = strings.TrimLeft(s, " ")
	i := strings.IndexByte(s, ' ')
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimLeft(s[i+1:], " ")
}

func fetchIsNonPeek(items string) bool {
	upper := strings.ToUpper(items)
	if strings.Contains(upper, "RFC822") && !strings.Contains(upper, "RFC822.SIZE") && !strings.Contains(upper, "RFC822.HEADER") {
		return true
	}
	// Look for BODY[ without .PEEK before it.
	idx := 0
	for {
		pos := strings.Index(upper[idx:], "BODY[")
		if pos < 0 {
			return false
		}
		return true
	}
}

func hasFlag(flags []string, target string) bool {
	for _, f := range flags {
		if strings.EqualFold(f, target) {
			return true
		}
	}
	return false
}

func uidInSet(uid uint32, seqSet string) bool {
	for _, part := range strings.Split(seqSet, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if colon := strings.IndexByte(part, ':'); colon >= 0 {
			loStr, hiStr := part[:colon], part[colon+1:]
			lo, err1 := strconv.ParseUint(loStr, 10, 32)
			if err1 != nil {
				continue
			}
			if hiStr == "*" {
				if uid >= uint32(lo) {
					return true
				}
				continue
			}
			hi, err2 := strconv.ParseUint(hiStr, 10, 32)
			if err2 != nil {
				continue
			}
			if lo > hi {
				lo, hi = hi, lo
			}
			if uid >= uint32(lo) && uid <= uint32(hi) {
				return true
			}
		} else {
			if part == "*" {
				return true
			}
			v, err := strconv.ParseUint(part, 10, 32)
			if err == nil && uid == uint32(v) {
				return true
			}
		}
	}
	return false
}

func (s *Server) writeFetchResponse(bw *bufio.Writer, seqNum int, msg Message, itemsStr string) error {
	upper := strings.ToUpper(itemsStr)
	var parts []string
	var bodyLiterals []struct {
		label string
		data  []byte
	}

	// Always include UID for UID FETCH.
	parts = append(parts, fmt.Sprintf("UID %d", msg.UID))
	if strings.Contains(upper, "FLAGS") {
		parts = append(parts, fmt.Sprintf("FLAGS (%s)", strings.Join(msg.Flags, " ")))
	}
	if strings.Contains(upper, "INTERNALDATE") {
		parts = append(parts, fmt.Sprintf("INTERNALDATE %q", msg.InternalDate.UTC().Format("02-Jan-2006 15:04:05 -0700")))
	}
	if strings.Contains(upper, "RFC822.SIZE") {
		parts = append(parts, fmt.Sprintf("RFC822.SIZE %d", s.listedSize(msg.Body)))
	}
	if s.opts.GmailExtensions && strings.Contains(upper, "X-GM-MSGID") {
		parts = append(parts, fmt.Sprintf("X-GM-MSGID %d", msg.GmailMsgID))
	}
	if s.opts.GmailExtensions && strings.Contains(upper, "X-GM-LABELS") {
		parts = append(parts, fmt.Sprintf("X-GM-LABELS (%s)", formatGmailLabels(msg.Labels)))
	}
	if strings.Contains(upper, "HEADER.FIELDS") {
		// Extract requested header field names between HEADER.FIELDS ( ... )
		fields := extractHeaderFieldNames(itemsStr)
		hdrBytes := filterHeaders(msg.Body, fields)
		label := fmt.Sprintf("BODY[HEADER.FIELDS (%s)]", strings.Join(fields, " "))
		bodyLiterals = append(bodyLiterals, struct {
			label string
			data  []byte
		}{label: label, data: hdrBytes})
	}
	if strings.Contains(upper, "BODY.PEEK[]") || strings.Contains(upper, "BODY[]") {
		s.mu.Lock()
		s.bodyFetchCount++
		s.mu.Unlock()
		bodyLiterals = append(bodyLiterals, struct {
			label string
			data  []byte
		}{label: "BODY[]", data: msg.Body})
	}

	if _, err := fmt.Fprintf(bw, "* %d FETCH (%s", seqNum, strings.Join(parts, " ")); err != nil {
		return err
	}
	for _, lit := range bodyLiterals {
		if _, err := fmt.Fprintf(bw, " %s {%d}\r\n", lit.label, len(lit.data)); err != nil {
			return err
		}
		if _, err := bw.Write(lit.data); err != nil {
			return err
		}
	}
	if _, err := bw.WriteString(")\r\n"); err != nil {
		return err
	}
	return bw.Flush()
}

func extractHeaderFieldNames(itemsStr string) []string {
	upper := strings.ToUpper(itemsStr)
	idx := strings.Index(upper, "HEADER.FIELDS")
	if idx < 0 {
		return nil
	}
	sub := itemsStr[idx+len("HEADER.FIELDS"):]
	open := strings.IndexByte(sub, '(')
	if open < 0 {
		return nil
	}
	closeIdx := strings.IndexByte(sub[open+1:], ')')
	if closeIdx < 0 {
		return nil
	}
	rawFields := strings.Fields(sub[open+1 : open+1+closeIdx])
	out := make([]string, 0, len(rawFields))
	for _, f := range rawFields {
		f = strings.Trim(f, `"`)
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

func filterHeaders(rawBody []byte, fields []string) []byte {
	want := make(map[string]bool, len(fields))
	for _, f := range fields {
		want[strings.ToLower(f)] = true
	}
	// Split header block from body.
	hdrBlock := rawBody
	if idx := bytes.Index(rawBody, []byte("\r\n\r\n")); idx >= 0 {
		hdrBlock = rawBody[:idx]
	} else if idx := bytes.Index(rawBody, []byte("\n\n")); idx >= 0 {
		hdrBlock = rawBody[:idx]
	}
	lines := strings.Split(strings.ReplaceAll(string(hdrBlock), "\r\n", "\n"), "\n")
	var out bytes.Buffer
	include := false
	for _, line := range lines {
		if line == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if include {
				out.WriteString(line)
				out.WriteString("\r\n")
			}
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			include = false
			continue
		}
		name := strings.ToLower(strings.TrimSpace(line[:colon]))
		include = want[name]
		if include {
			out.WriteString(line)
			out.WriteString("\r\n")
		}
	}
	out.WriteString("\r\n")
	return out.Bytes()
}

func parseAppendCommand(br *bufio.Reader, bw *bufio.Writer, rest string) (mailbox string, flags []string, internalDate time.Time, body []byte, err error) {
	cur := strings.TrimLeft(rest, " ")
	// 1. Mailbox name (quoted, literal, or atom)
	if len(cur) == 0 {
		return "", nil, time.Time{}, nil, fmt.Errorf("missing mailbox")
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
		mailbox = b.String()
		cur = strings.TrimLeft(cur[i:], " ")
	} else {
		i := strings.IndexByte(cur, ' ')
		if i < 0 {
			return "", nil, time.Time{}, nil, fmt.Errorf("missing literal")
		}
		mailbox = cur[:i]
		cur = strings.TrimLeft(cur[i+1:], " ")
	}

	// 2. Optional flags list (...)
	if len(cur) > 0 && cur[0] == '(' {
		end := strings.IndexByte(cur, ')')
		if end < 0 {
			return "", nil, time.Time{}, nil, fmt.Errorf("unterminated flags")
		}
		flags = strings.Fields(cur[1:end])
		cur = strings.TrimLeft(cur[end+1:], " ")
	}

	// 3. Optional internal date "..."
	if len(cur) > 0 && cur[0] == '"' {
		end := strings.IndexByte(cur[1:], '"')
		if end < 0 {
			return "", nil, time.Time{}, nil, fmt.Errorf("unterminated date")
		}
		dateStr := cur[1 : 1+end]
		for _, layout := range []string{
			"02-Jan-2006 15:04:05 -0700",
			"_2-Jan-2006 15:04:05 -0700",
			"2-Jan-2006 15:04:05 -0700",
		} {
			if t, parseErr := time.Parse(layout, dateStr); parseErr == nil {
				internalDate = t
				break
			}
		}
		cur = strings.TrimLeft(cur[2+end:], " ")
	}

	// 4. Message literal {N} or {N+}
	if len(cur) == 0 || cur[0] != '{' {
		return "", nil, time.Time{}, nil, fmt.Errorf("expected literal")
	}
	end := strings.IndexByte(cur, '}')
	if end < 0 {
		return "", nil, time.Time{}, nil, fmt.Errorf("unterminated literal")
	}
	spec := cur[1:end]
	nonSync := strings.HasSuffix(spec, "+")
	spec = strings.TrimSuffix(spec, "+")
	n, err := strconv.Atoi(spec)
	if err != nil || n < 0 {
		return "", nil, time.Time{}, nil, fmt.Errorf("invalid literal size")
	}
	if !nonSync {
		if _, err := bw.WriteString("+ Ready for literal data\r\n"); err != nil {
			return "", nil, time.Time{}, nil, err
		}
		if err := bw.Flush(); err != nil {
			return "", nil, time.Time{}, nil, err
		}
	}
	body = make([]byte, n)
	if _, err := io.ReadFull(br, body); err != nil {
		return "", nil, time.Time{}, nil, err
	}
	// Consume trailing CRLF after literal.
	if _, err := br.ReadString('\n'); err != nil {
		return "", nil, time.Time{}, nil, err
	}
	return mailbox, flags, internalDate, body, nil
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
