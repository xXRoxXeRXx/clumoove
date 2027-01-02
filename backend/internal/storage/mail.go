package storage

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/textproto"
	"strings"
	"time"
)

// Typed sentinel errors for IMAP transfer outcomes.
var (
	// ErrIMAPMailboxFull reports that the target mailbox rejected a message
	// because it is full / over quota. The job must stop immediately with a
	// typed error code rather than failing remaining messages one by one.
	ErrIMAPMailboxFull = errors.New("imap target mailbox is full")

	// ErrIMAPMessageRejected reports that the target permanently rejected a
	// single message (for example oversized or malformed). It wraps
	// ErrPermanentTransfer so the task fails alone while the job continues.
	ErrIMAPMessageRejected = fmt.Errorf("imap message rejected: %w", ErrPermanentTransfer)

	// ErrIMAPRateLimit reports that the mail provider rejected a command
	// because a temporary transfer or bandwidth limit was reached (distinct
	// from ErrIMAPMailboxFull and ErrIMAPAuth). Callers should also check for
	// *RetryAfterError to determine when to resume.
	ErrIMAPRateLimit = errors.New("imap provider rate limit reached")
)

// DefaultIMAPRateLimitDelay is used when an IMAP server reports a temporary
// rate/bandwidth limit without specifying an explicit retry-after window.
const DefaultIMAPRateLimitDelay = time.Hour

// IMAPRateLimitDelay returns the retry delay embedded in an IMAP rate-limit
// error, falling back to DefaultIMAPRateLimitDelay when none is specified.
func IMAPRateLimitDelay(err error) time.Duration {
	var retryAfter *RetryAfterError
	if errors.As(err, &retryAfter) && retryAfter.After > 0 {
		return retryAfter.After
	}
	return DefaultIMAPRateLimitDelay
}

// MailMessage describes one email message indexed from an IMAP folder.
type MailMessage struct {
	Folder       string
	Mailbox      string
	UIDValidity  uint32
	UID          uint32
	Size         int64
	InternalDate time.Time
	Flags        []string
	Keywords     []string
	Labels       []string
	GmailMsgID   uint64
	MessageID    string
	Date         string
	From         string
	Subject      string
}

// MailDuplicateQuery identifies a message when checking a target folder for an
// existing copy. When MessageID is non-empty, MessageID, Date, From, and
// Subject must all match together. When MessageID is empty, Date, From,
// Subject, and Size must all match together.
type MailDuplicateQuery struct {
	MessageID string
	Date      string
	From      string
	Subject   string
	Size      int64
}

// MailAppendOptions configures message metadata stored during IMAP APPEND.
type MailAppendOptions struct {
	InternalDate time.Time
	Flags        []string
	Keywords     []string
}

// MailAppendResult reports the outcome of storing a message in a target mailbox.
type MailAppendResult struct {
	TargetResourceID string
	Mailbox          string
	UIDValidity      uint32
	UID              uint32
	StoredSize       int64
	DroppedKeywords  []string
}

// MailSource is an optional read-only capability implemented by mailbox
// providers (such as IMAPProvider) for indexing and streaming messages without
// modifying source state.
type MailSource interface {
	ListMailMessages(ctx context.Context, folderPath string) ([]MailMessage, error)
	StreamMailMessage(ctx context.Context, mailbox string, uidValidity, uid uint32) (io.ReadCloser, error)
}

// MailTarget is an optional capability implemented by mailbox targets for
// duplicate lookup and appending messages with date, flags, and keywords.
type MailTarget interface {
	FindMailDuplicate(ctx context.Context, targetFolder string, q MailDuplicateQuery) (bool, error)
	AppendMailMessage(ctx context.Context, targetFolder string, body io.Reader, size int64, opts MailAppendOptions) (MailAppendResult, error)
}

// MailDuplicateMatch describes an existing message located on a mailbox target,
// including its IMAP identity and any Gmail labels already applied.
type MailDuplicateMatch struct {
	Found       bool
	Mailbox     string
	UIDValidity uint32
	UID         uint32
	Labels      []string
}

// MailLabelTarget is an optional capability implemented by mailbox targets
// that support Gmail's X-GM-EXT-1 label extension.
type MailLabelTarget interface {
	SupportsGmailLabels(ctx context.Context) (bool, error)
	FindMailDuplicateWithLabels(ctx context.Context, targetFolder string, q MailDuplicateQuery) (MailDuplicateMatch, error)
	ApplyMailLabels(ctx context.Context, mailbox string, uidValidity, uid uint32, labels []string) (applied []string, rejected []string, err error)
}

// MailDuplicateMatches reports whether candidate matches query according to
// the mail duplicate rules:
//   - With a Message-ID: Message-ID, Date, From, and Subject must all match.
//   - Without a Message-ID: Date, From, Subject, and Size must all match.
func MailDuplicateMatches(query, candidate MailDuplicateQuery) bool {
	qMsgID := normalizeMailMessageID(query.MessageID)
	cMsgID := normalizeMailMessageID(candidate.MessageID)

	if qMsgID != "" {
		if qMsgID != cMsgID {
			return false
		}
		return normalizeMailDate(query.Date) == normalizeMailDate(candidate.Date) &&
			normalizeMailHeaderValue(query.From) == normalizeMailHeaderValue(candidate.From) &&
			normalizeMailHeaderValue(query.Subject) == normalizeMailHeaderValue(candidate.Subject)
	}
	if cMsgID != "" {
		return false
	}
	return normalizeMailDate(query.Date) == normalizeMailDate(candidate.Date) &&
		normalizeMailHeaderValue(query.From) == normalizeMailHeaderValue(candidate.From) &&
		normalizeMailHeaderValue(query.Subject) == normalizeMailHeaderValue(candidate.Subject) &&
		query.Size == candidate.Size
}

// MailFingerprint computes a deterministic SHA-256 fingerprint for a message in
// targetFolder, used by a migration's own transferred-message record to detect
// duplicates even when UIDVALIDITY changes.
func MailFingerprint(targetFolder string, q MailDuplicateQuery) string {
	h := sha256.New()
	writePart := func(v string) {
		_, _ = h.Write([]byte(v))
		_, _ = h.Write([]byte{0})
	}
	writePart(strings.Trim(strings.TrimSpace(targetFolder), "/"))
	msgID := normalizeMailMessageID(q.MessageID)
	writePart(msgID)
	writePart(normalizeMailDate(q.Date))
	writePart(normalizeMailHeaderValue(q.From))
	writePart(normalizeMailHeaderValue(q.Subject))
	if msgID == "" {
		writePart(fmt.Sprintf("%d", q.Size))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ParseMailHeaders extracts Message-ID, Date, From, and Subject from an RFC
// 5322 header block.
func ParseMailHeaders(raw []byte) (messageID, date, from, subject string) {
	if len(raw) == 0 {
		return "", "", "", ""
	}
	// Ensure header block ends with blank line for textproto.ReadMIMEHeader.
	normalized := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	if !bytes.HasSuffix(normalized, []byte("\n\n")) {
		if bytes.HasSuffix(normalized, []byte("\n")) {
			normalized = append(normalized, '\n')
		} else {
			normalized = append(normalized, '\n', '\n')
		}
	}
	tp := textproto.NewReader(bufio.NewReader(bytes.NewReader(normalized)))
	hdr, _ := tp.ReadMIMEHeader()
	if hdr == nil {
		return "", "", "", ""
	}
	dec := new(mime.WordDecoder)
	decodeVal := func(v string) string {
		v = strings.TrimSpace(v)
		if v == "" {
			return ""
		}
		if decoded, err := dec.DecodeHeader(v); err == nil {
			return strings.TrimSpace(decoded)
		}
		return v
	}
	messageID = strings.TrimSpace(hdr.Get("Message-Id"))
	date = strings.TrimSpace(hdr.Get("Date"))
	from = decodeVal(hdr.Get("From"))
	subject = decodeVal(hdr.Get("Subject"))
	return messageID, date, from, subject
}

func normalizeMailMessageID(v string) string {
	return strings.ToLower(strings.TrimSpace(v))
}

func normalizeMailHeaderValue(v string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(v))), " ")
}

func normalizeMailDate(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	for _, layout := range []string{
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		time.RFC3339,
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 MST",
		"Mon, 2 Jan 2006 15:04:05 -0700 (MST)",
	} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return strings.ToLower(v)
}
