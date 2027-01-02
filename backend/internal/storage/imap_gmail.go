package storage

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/emersion/go-imap/v2"
)

// imapGmailMeta holds Gmail X-GM-EXT-1 attributes fetched for a single UID.
type imapGmailMeta struct {
	GmailMsgID uint64
	Labels     []string
}

// imapGmailExtSession maintains a lightweight TLS-verified IMAP session used
// exclusively for Gmail's X-GM-EXT-1 commands (X-GM-MSGID, X-GM-LABELS, and
// +X-GM-LABELS) which go-imap/v2 does not expose natively.
// All methods are called with IMAPProvider.mu held.
type imapGmailExtSession struct {
	conn net.Conn
	br   *bufio.Reader
	bw   *bufio.Writer
	tag  int
	// failure is the lowercased text after the status of the last command that
	// was not accepted. It is only classified, never logged or returned.
	failure string
}

func (s *imapGmailExtSession) close() {
	if s == nil {
		return
	}
	if s.conn != nil {
		_, _ = s.bw.WriteString("G0 LOGOUT\r\n")
		_ = s.bw.Flush()
		_ = s.conn.Close()
		s.conn = nil
	}
}

func (s *imapGmailExtSession) nextTag() string {
	s.tag++
	return fmt.Sprintf("G%d", s.tag)
}

// Limits for what a server can make this session keep in memory. They are far
// above what Gmail sends for the largest mailboxes.
const (
	maxGmailLineBytes     = 1 << 20
	maxGmailResponseBytes = 256 << 20
	maxGmailAuthLines     = 100
)

var errIMAPCommandInvalid = errors.New("imap command contains a line break")

func (s *imapGmailExtSession) runCmd(cmd string) (status string, untagged []string, err error) {
	// A line break would start another command.
	if strings.ContainsAny(cmd, "\r\n\x00") {
		return "", nil, errIMAPCommandInvalid
	}
	var received int
	tag := s.nextTag()
	if _, err = s.bw.WriteString(tag + " " + cmd + "\r\n"); err != nil {
		return "", nil, err
	}
	if err = s.bw.Flush(); err != nil {
		return "", nil, err
	}
	for {
		line, readErr := s.readLine()
		if readErr != nil {
			return "", untagged, readErr
		}
		if strings.HasPrefix(line, tag+" ") {
			rest := strings.TrimPrefix(line, tag+" ")
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				return "", untagged, errors.New("malformed tagged IMAP response")
			}
			status = strings.ToUpper(fields[0])
			s.failure = ""
			if status != "OK" {
				s.failure = strings.ToLower(strings.Join(fields[1:], " "))
			}
			return status, untagged, nil
		}
		if strings.HasPrefix(line, "* ") {
			if received += len(line); received > maxGmailResponseBytes {
				return "", nil, errLineTooLong
			}
			untagged = append(untagged, line)
		}
	}
}

// readLine reads one response line. Labels may arrive as literals, which span
// several lines, so they are folded back into quoted strings.
func (s *imapGmailExtSession) readLine() (string, error) {
	var line strings.Builder
	for {
		part, err := readBoundedLine(s.br, maxGmailLineBytes-line.Len())
		if err != nil {
			return "", err
		}
		part = strings.TrimRight(part, "\r\n")
		open := strings.LastIndexByte(part, '{')
		if open < 0 || !strings.HasSuffix(part, "}") {
			line.WriteString(part)
			return line.String(), nil
		}
		size, err := strconv.ParseUint(part[open+1:len(part)-1], 10, 16)
		if err != nil {
			line.WriteString(part)
			return line.String(), nil
		}
		literal := make([]byte, size)
		if _, err := io.ReadFull(s.br, literal); err != nil {
			return "", err
		}
		line.WriteString(part[:open])
		line.WriteString(quoteIMAPAtomOrString(string(literal)))
	}
}

// commandError types the failure of the last command.
func (s *imapGmailExtSession) commandError(operation string) error {
	var code imap.ResponseCode
	if strings.HasPrefix(s.failure, "[") {
		if end := strings.IndexAny(s.failure, " ]"); end > 0 {
			code = imap.ResponseCode(strings.ToUpper(s.failure[1:end]))
		}
	}
	if isIMAPRateLimitError(code, s.failure) {
		return imapRateLimitError(s.failure)
	}
	return fmt.Errorf("imap gmail %s failed", operation)
}

func (p *IMAPProvider) ensureGmailExtSessionLocked(ctx context.Context) (*imapGmailExtSession, error) {
	if p.gmailExt != nil {
		if status, _, err := p.gmailExt.runCmd("NOOP"); err == nil && status == "OK" {
			return p.gmailExt, nil
		}
		p.gmailExt.close()
		p.gmailExt = nil
	}
	sess, err := p.dialGmailExtSessionLocked(ctx, false)
	if err != nil {
		return nil, err
	}
	p.gmailExt = sess
	return sess, nil
}

func (p *IMAPProvider) dialGmailExtSessionLocked(ctx context.Context, refreshed bool) (*imapGmailExtSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, imapConnectTimeout)
		defer cancel()
	}

	rawConn, err := p.dial(ctx)
	if err != nil {
		return nil, ErrServerUnreachable
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = rawConn.Close()
	})
	defer stopCancel()

	tlsCfg := p.effectiveTLSConfig()
	var conn net.Conn
	var br *bufio.Reader
	var bw *bufio.Writer

	switch p.mode {
	case imapImplicitTLS:
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, classifyIMAPTLSError(err)
		}
		conn = tlsConn
		br = bufio.NewReader(conn)
		bw = bufio.NewWriter(conn)
		if _, err := readBoundedLine(br, maxGmailLineBytes); err != nil {
			_ = conn.Close()
			return nil, ErrServerUnreachable
		}
	case imapStartTLS:
		br = bufio.NewReader(rawConn)
		bw = bufio.NewWriter(rawConn)
		if _, err := readBoundedLine(br, maxGmailLineBytes); err != nil {
			_ = rawConn.Close()
			return nil, ErrServerUnreachable
		}
		tmp := &imapGmailExtSession{conn: rawConn, br: br, bw: bw}
		status, _, err := tmp.runCmd("STARTTLS")
		if err != nil || status != "OK" {
			_ = rawConn.Close()
			return nil, ErrTLSCertificate
		}
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, classifyIMAPTLSError(err)
		}
		conn = tlsConn
		br = bufio.NewReader(conn)
		bw = bufio.NewWriter(conn)
	default:
		_ = rawConn.Close()
		return nil, ErrTLSCertificate
	}

	sess := &imapGmailExtSession{conn: conn, br: br, bw: bw}

	var authOK bool
	if p.authMode == imapAuthXOAUTH2 {
		ir := base64.StdEncoding.EncodeToString([]byte("user=" + p.Username + "\x01auth=Bearer " + p.Password + "\x01\x01"))
		tag := sess.nextTag()
		if _, err := sess.bw.WriteString(tag + " AUTHENTICATE XOAUTH2 " + ir + "\r\n"); err != nil {
			sess.close()
			return nil, ErrServerUnreachable
		}
		if err := sess.bw.Flush(); err != nil {
			sess.close()
			return nil, ErrServerUnreachable
		}
		for lines := 0; ; lines++ {
			line, readErr := readBoundedLine(sess.br, maxGmailLineBytes)
			if readErr != nil || lines >= maxGmailAuthLines {
				sess.close()
				return nil, ErrServerUnreachable
			}
			line = strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(line, "+") {
				// Empty response to XOAUTH2 error challenge so server finishes with tagged NO.
				_, _ = sess.bw.WriteString("\r\n")
				_ = sess.bw.Flush()
				continue
			}
			if strings.HasPrefix(line, tag+" ") {
				fields := strings.Fields(strings.TrimPrefix(line, tag+" "))
				authOK = len(fields) > 0 && strings.EqualFold(fields[0], "OK")
				if !authOK && len(fields) > 1 {
					sess.failure = strings.ToLower(strings.Join(fields[1:], " "))
				}
				break
			}
		}
	} else {
		status, _, loginErr := sess.runCmd(fmt.Sprintf("LOGIN %s %s", quoteIMAPAtomOrString(p.Username), quoteIMAPAtomOrString(p.Password)))
		if loginErr != nil {
			sess.close()
			if errors.Is(loginErr, errIMAPCommandInvalid) {
				return nil, ErrIMAPAuth
			}
			return nil, ErrServerUnreachable
		}
		authOK = status == "OK"
	}

	if !authOK {
		sess.close()
		if limited := sess.commandError("login"); errors.Is(limited, ErrIMAPRateLimit) {
			return nil, limited
		}
		if p.authMode == imapAuthXOAUTH2 && !refreshed && p.tokenRefresher != nil {
			tok, refreshErr := p.tokenRefresher(ctx, true)
			if refreshErr != nil || tok == "" {
				return nil, ErrIMAPAuth
			}
			p.Password = tok
			return p.dialGmailExtSessionLocked(ctx, true)
		}
		return nil, ErrIMAPAuth
	}

	return sess, nil
}

// fetchGmailMetaLocked opens mailbox read-only (EXAMINE) and fetches
// X-GM-MSGID and X-GM-LABELS for uidSet (for example "1:*" or "42").
func (p *IMAPProvider) fetchGmailMetaLocked(ctx context.Context, mailbox, uidSet string) (map[uint32]imapGmailMeta, error) {
	sess, err := p.ensureGmailExtSessionLocked(ctx)
	if err != nil {
		return nil, err
	}
	encodedMB := quoteIMAPAtomOrString(encodeIMAPModifiedUTF7(mailbox))
	status, _, err := sess.runCmd("EXAMINE " + encodedMB)
	if err != nil {
		sess.close()
		p.gmailExt = nil
		return nil, ErrServerUnreachable
	}
	if status != "OK" {
		return nil, sess.commandError("examine")
	}
	status, untagged, err := sess.runCmd(fmt.Sprintf("UID FETCH %s (UID X-GM-MSGID X-GM-LABELS)", uidSet))
	if err != nil {
		sess.close()
		p.gmailExt = nil
		return nil, ErrServerUnreachable
	}
	if status != "OK" {
		return nil, sess.commandError("fetch")
	}

	result := make(map[uint32]imapGmailMeta, len(untagged))
	for _, line := range untagged {
		uid, meta, ok := parseGmailFetchLine(line)
		if !ok {
			if strings.Contains(strings.ToUpper(line), "X-GM-LABELS") {
				return nil, errors.New("imap gmail label response is malformed")
			}
			continue
		}
		result[uid] = meta
	}
	return result, nil
}

// storeGmailLabelsLocked opens mailbox read-write (SELECT) and applies
// +X-GM-LABELS for uid. If the batch fails with NO (for example a server
// disallows a specific system label), it falls back to applying each label
// individually so allowed labels still succeed.
func (p *IMAPProvider) storeGmailLabelsLocked(ctx context.Context, mailbox string, uidValidity, uid uint32, labels []string) (applied []string, rejected []string, err error) {
	clean := make([]string, 0, len(labels))
	seen := make(map[string]bool, len(labels))
	for _, l := range labels {
		l = strings.TrimSpace(l)
		if l == "" || strings.EqualFold(l, `\All`) {
			continue
		}
		key := l
		if strings.HasPrefix(l, `\`) {
			key = strings.ToLower(l)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		clean = append(clean, l)
	}
	if len(clean) == 0 {
		return nil, nil, nil
	}

	sess, err := p.ensureGmailExtSessionLocked(ctx)
	if err != nil {
		return nil, nil, err
	}
	encodedMB := quoteIMAPAtomOrString(encodeIMAPModifiedUTF7(mailbox))
	status, untagged, err := sess.runCmd("SELECT " + encodedMB)
	if err != nil {
		sess.close()
		p.gmailExt = nil
		return nil, nil, ErrServerUnreachable
	}
	if status != "OK" {
		return nil, nil, sess.commandError("select")
	}
	if uidValidity != 0 {
		if serverUV := parseUIDValidityFromUntagged(untagged); serverUV != 0 && serverUV != uidValidity {
			return nil, nil, ErrIMAPUIDValidityChanged
		}
	}

	// Try applying all labels in one command first.
	status, _, err = sess.runCmd(fmt.Sprintf("UID STORE %d +X-GM-LABELS.SILENT (%s)", uid, formatIMAPGmailLabels(clean)))
	if err != nil {
		sess.close()
		p.gmailExt = nil
		return nil, nil, ErrServerUnreachable
	}
	if status == "OK" {
		return clean, nil, nil
	}

	if limited := sess.commandError("store"); errors.Is(limited, ErrIMAPRateLimit) {
		return nil, nil, limited
	}

	// Fall back to applying one label at a time so a single disallowed system
	// label does not block the remaining labels.
	for _, l := range clean {
		st, _, storeErr := sess.runCmd(fmt.Sprintf("UID STORE %d +X-GM-LABELS.SILENT (%s)", uid, formatIMAPGmailLabels([]string{l})))
		if storeErr != nil {
			sess.close()
			p.gmailExt = nil
			return applied, rejected, ErrServerUnreachable
		}
		if st == "OK" {
			applied = append(applied, l)
		} else {
			rejected = append(rejected, l)
		}
	}
	return applied, rejected, nil
}

func parseUIDValidityFromUntagged(lines []string) uint32 {
	for _, line := range lines {
		upper := strings.ToUpper(line)
		idx := strings.Index(upper, "[UIDVALIDITY ")
		if idx < 0 {
			continue
		}
		sub := line[idx+len("[UIDVALIDITY "):]
		end := strings.IndexByte(sub, ']')
		if end > 0 {
			if v, err := strconv.ParseUint(strings.TrimSpace(sub[:end]), 10, 32); err == nil {
				return uint32(v)
			}
		}
	}
	return 0
}

func parseGmailFetchLine(line string) (uint32, imapGmailMeta, bool) {
	upper := strings.ToUpper(line)
	fetchIdx := strings.Index(upper, " FETCH (")
	if fetchIdx < 0 {
		return 0, imapGmailMeta{}, false
	}
	body := line[fetchIdx+len(" FETCH ("):]
	if strings.HasSuffix(body, ")") {
		body = body[:len(body)-1]
	}

	var uid uint32
	var meta imapGmailMeta

	// Parse UID
	if val, ok := extractFetchNumericField(body, "UID"); ok {
		uid = uint32(val)
	}
	// Parse X-GM-MSGID
	if val, ok := extractFetchNumericField(body, "X-GM-MSGID"); ok {
		meta.GmailMsgID = val
	}
	// Parse X-GM-LABELS (...)
	labels, ok := extractFetchGmailLabels(body)
	meta.Labels = labels
	return uid, meta, ok && uid != 0
}

func extractFetchNumericField(body, field string) (uint64, bool) {
	upper := strings.ToUpper(body)
	needle := field + " "
	for offset := 0; offset < len(upper); {
		idx := strings.Index(upper[offset:], needle)
		if idx < 0 {
			return 0, false
		}
		pos := offset + idx
		if pos > 0 && upper[pos-1] != ' ' && upper[pos-1] != '(' {
			offset = pos + len(needle)
			continue
		}
		rest := strings.TrimLeft(body[pos+len(needle):], " ")
		end := 0
		for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
			end++
		}
		if end == 0 {
			return 0, false
		}
		v, err := strconv.ParseUint(rest[:end], 10, 64)
		return v, err == nil
	}
	return 0, false
}

func extractFetchGmailLabels(body string) ([]string, bool) {
	upper := strings.ToUpper(body)
	idx := strings.Index(upper, "X-GM-LABELS")
	if idx < 0 {
		return nil, false
	}
	rest := strings.TrimLeft(body[idx+len("X-GM-LABELS"):], " ")
	if len(rest) == 0 || rest[0] != '(' {
		return nil, false
	}
	// Find matching closing parenthesis respecting quoted strings.
	inQuote := false
	end := -1
	for i := 1; i < len(rest); i++ {
		if inQuote {
			if rest[i] == '\\' && i+1 < len(rest) {
				i++
				continue
			}
			if rest[i] == '"' {
				inQuote = false
			}
			continue
		}
		if rest[i] == '"' {
			inQuote = true
			continue
		}
		if rest[i] == ')' {
			end = i
			break
		}
	}
	if end < 0 {
		return nil, false
	}
	inner := strings.TrimSpace(rest[1:end])
	if inner == "" {
		return nil, true
	}

	var labels []string
	for i := 0; i < len(inner); {
		for i < len(inner) && inner[i] == ' ' {
			i++
		}
		if i >= len(inner) {
			break
		}
		if inner[i] == '"' {
			var b strings.Builder
			i++
			for i < len(inner) {
				if inner[i] == '\\' && i+1 < len(inner) {
					b.WriteByte(inner[i+1])
					i += 2
					continue
				}
				if inner[i] == '"' {
					i++
					break
				}
				b.WriteByte(inner[i])
				i++
			}
			val := b.String()
			if strings.HasPrefix(val, `\`) {
				labels = append(labels, val)
			} else {
				labels = append(labels, decodeIMAPModifiedUTF7(val))
			}
			continue
		}
		start := i
		for i < len(inner) && inner[i] != ' ' {
			i++
		}
		atom := inner[start:i]
		if strings.HasPrefix(atom, `\`) {
			labels = append(labels, atom)
		} else {
			labels = append(labels, decodeIMAPModifiedUTF7(atom))
		}
	}
	return labels, true
}

// gmailSystemLabelNames are the labels that Gmail expects without quotes.
var gmailSystemLabelNames = map[string]bool{
	`\inbox`: true, `\sent`: true, `\draft`: true, `\drafts`: true, `\starred`: true, `\flagged`: true,
	`\important`: true, `\junk`: true, `\spam`: true, `\trash`: true, `\muted`: true,
}

// formatIMAPGmailLabels writes labels for a STORE command. Labels come from other
// servers and from backups, so only known system labels are written as they are.
func formatIMAPGmailLabels(labels []string) string {
	parts := make([]string, 0, len(labels))
	for _, lbl := range labels {
		if lbl == "" {
			continue
		}
		if gmailSystemLabelNames[strings.ToLower(lbl)] {
			parts = append(parts, lbl)
		} else {
			parts = append(parts, quoteIMAPAtomOrString(encodeIMAPModifiedUTF7(lbl)))
		}
	}
	return strings.Join(parts, " ")
}

func quoteIMAPAtomOrString(s string) string {
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

var imapModifiedUTF7 = base64.NewEncoding("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+,").WithPadding(base64.NoPadding)

func encodeIMAPModifiedUTF7(s string) string {
	var out strings.Builder
	var nonASCII []rune
	flush := func() {
		if len(nonASCII) == 0 {
			return
		}
		u16 := utf16.Encode(nonASCII)
		b := make([]byte, len(u16)*2)
		for i, v := range u16 {
			b[2*i] = byte(v >> 8)
			b[2*i+1] = byte(v)
		}
		out.WriteByte('&')
		out.WriteString(imapModifiedUTF7.EncodeToString(b))
		out.WriteByte('-')
		nonASCII = nonASCII[:0]
	}
	for _, r := range s {
		if r >= 0x20 && r <= 0x7e {
			flush()
			if r == '&' {
				out.WriteString("&-")
			} else {
				out.WriteRune(r)
			}
		} else {
			nonASCII = append(nonASCII, r)
		}
	}
	flush()
	return out.String()
}

func decodeIMAPModifiedUTF7(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '&' {
			out.WriteByte(s[i])
			i++
			continue
		}
		end := strings.IndexByte(s[i+1:], '-')
		if end < 0 {
			out.WriteString(s[i:])
			break
		}
		if end == 0 {
			out.WriteByte('&')
			i += 2
			continue
		}
		encoded := s[i+1 : i+1+end]
		raw, err := imapModifiedUTF7.DecodeString(encoded)
		if err != nil || len(raw)%2 != 0 {
			out.WriteString(s[i : i+2+end])
			i += 2 + end
			continue
		}
		u16 := make([]uint16, len(raw)/2)
		for j := range u16 {
			u16[j] = uint16(raw[2*j])<<8 | uint16(raw[2*j+1])
		}
		for _, r := range utf16.Decode(u16) {
			out.WriteRune(r)
		}
		i += 2 + end
	}
	return out.String()
}
