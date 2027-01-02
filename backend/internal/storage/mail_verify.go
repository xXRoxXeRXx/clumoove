package storage

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/textproto"
	"strings"
)

const (
	maxMailHeaderBytes = 1 << 20 // 1 MiB cap for RFC 5322 header blocks
	maxMIMEDepth       = 16
	maxMIMEParts       = 10000
	streamCopyBufSize  = 32 * 1024
)

// ErrIMAPContentMismatch reports that a message read back from the target
// mailbox after a size mismatch differs in its main headers, text, or
// attachments. It wraps ErrPermanentTransfer so the task fails alone.
var ErrIMAPContentMismatch = fmt.Errorf("imap message content mismatch: %w", ErrPermanentTransfer)

// MailPartDigest summarizes one text or attachment part of an email message
// using a streaming SHA-256 hash so large attachments are never buffered in RAM.
type MailPartDigest struct {
	MediaType string
	Filename  string
	Size      int64
	Hash      string
}

// MailContentDigest captures the normalized main headers and streaming hashes
// of all text and attachment parts of an RFC 5322 / MIME message.
type MailContentDigest struct {
	From        string
	To          string
	Cc          string
	Subject     string
	Date        string
	MessageID   string
	TextParts   []MailPartDigest
	Attachments []MailPartDigest
}

// MailContentDiff describes the result of comparing two MailContentDigests.
type MailContentDiff struct {
	Equal  bool
	Kind   string // "header", "text", "attachment" (safe for server logs)
	Reason string // human-readable reason (contains no subject/addresses/body)
}

// DigestMailContent streams an RFC 5322 message from r and computes a
// MailContentDigest in O(1) memory with respect to attachment and body size.
func DigestMailContent(r io.Reader) (MailContentDigest, error) {
	br := bufio.NewReaderSize(r, streamCopyBufSize)
	hdr, err := readBoundedMIMEHeader(br)
	if err != nil {
		return MailContentDigest{}, fmt.Errorf("read mail headers: %w", err)
	}

	digest := mainHeaderDigest(hdr)
	d := mimeDigester{out: &digest, buf: make([]byte, streamCopyBufSize)}
	if err := d.entity(hdr, br, 0); err != nil {
		return MailContentDigest{}, err
	}
	return digest, nil
}

func mainHeaderDigest(hdr textproto.MIMEHeader) MailContentDigest {
	return MailContentDigest{
		From:      normalizeMailHeaderValue(decodeMailHeader(hdr.Get("From"))),
		To:        normalizeMailHeaderValue(decodeMailHeader(hdr.Get("To"))),
		Cc:        normalizeMailHeaderValue(decodeMailHeader(hdr.Get("Cc"))),
		Subject:   normalizeMailHeaderValue(decodeMailHeader(hdr.Get("Subject"))),
		Date:      normalizeMailDate(hdr.Get("Date")),
		MessageID: normalizeMailMessageID(hdr.Get("Message-Id")),
	}
}

// digestRawMailContent is DigestMailContent for messages with malformed MIME. It
// takes the whole body as one part, so it only fails if r does or if the header
// is too large.
func digestRawMailContent(r io.Reader) (MailContentDigest, error) {
	br := bufio.NewReaderSize(r, streamCopyBufSize)
	block, err := readMailHeaderBlock(br)
	if err != nil {
		return MailContentDigest{}, err
	}
	hdr, _ := parseMIMEHeader(block) // A malformed line ends the header early.
	digest := mainHeaderDigest(hdr)

	h := sha256.New()
	norm := &crlfNormalizingWriter{dst: h}
	size, err := io.CopyBuffer(norm, br, make([]byte, streamCopyBufSize))
	if err == nil {
		err = norm.Flush()
	}
	if err != nil {
		return MailContentDigest{}, err
	}
	digest.TextParts = []MailPartDigest{{MediaType: "message/rfc822", Size: size, Hash: hex.EncodeToString(h.Sum(nil))}}
	return digest, nil
}

// VerifyStoredMail reads a stored message back and compares its content with the
// original. It is used when only the stored size differs, which servers cause by
// harmless rewrites. A real difference returns ErrIMAPContentMismatch. Messages
// that cannot be parsed are compared by their main headers and raw body, because
// many old messages are malformed and still have to arrive unchanged.
func VerifyStoredMail(ctx context.Context, openStored, openOriginal func(context.Context) (io.ReadCloser, error)) (MailContentDiff, error) {
	storedDigest, storedErr := digestOpenedMail(ctx, openStored, DigestMailContent)
	if isMailReadError(storedErr) {
		return MailContentDiff{}, fmt.Errorf("failed to read back mail message from target: %w", storedErr)
	}
	originalDigest, originalErr := digestOpenedMail(ctx, openOriginal, DigestMailContent)
	if isMailReadError(originalErr) {
		return MailContentDiff{}, fmt.Errorf("failed to read mail message from source again: %w", originalErr)
	}
	if storedErr != nil || originalErr != nil {
		storedDigest, storedErr = digestOpenedMail(ctx, openStored, digestRawMailContent)
		if errors.Is(storedErr, errMailHeaderTooLarge) {
			return MailContentDiff{Kind: "header", Reason: "stored message header is too large to compare"}, ErrIMAPContentMismatch
		}
		if storedErr != nil {
			return MailContentDiff{}, fmt.Errorf("failed to read back mail message from target: %w", storedErr)
		}
		originalDigest, originalErr = digestOpenedMail(ctx, openOriginal, digestRawMailContent)
		if originalErr != nil {
			return MailContentDiff{}, fmt.Errorf("failed to read mail message from source again: %w", originalErr)
		}
	}
	diff := CompareMailContent(originalDigest, storedDigest)
	if !diff.Equal {
		return diff, ErrIMAPContentMismatch
	}
	return diff, nil
}

// mailOpenError marks a message that could not be opened at all.
type mailOpenError struct{ error }

func (e mailOpenError) Unwrap() error { return e.error }

func digestOpenedMail(ctx context.Context, open func(context.Context) (io.ReadCloser, error), digest func(io.Reader) (MailContentDigest, error)) (MailContentDigest, error) {
	stream, err := open(ctx)
	if err != nil {
		return MailContentDigest{}, mailOpenError{err}
	}
	defer stream.Close()
	return digest(stream)
}

// isMailReadError tells failures of the connection from malformed content.
func isMailReadError(err error) bool {
	var notOpened mailOpenError
	if errors.As(err, &notOpened) {
		return true
	}
	for _, failure := range []error{ErrServerUnreachable, ErrIMAPRateLimit, ErrIMAPAuth, ErrNotFound, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, failure) {
			return true
		}
	}
	return false
}

// CompareMailContent compares source and target MailContentDigests across main
// headers, text parts, and attachments.
func CompareMailContent(source, target MailContentDigest) MailContentDiff {
	type headerCheck struct {
		name string
		s, t string
	}
	for _, hc := range []headerCheck{
		{"From", source.From, target.From},
		{"To", source.To, target.To},
		{"Cc", source.Cc, target.Cc},
		{"Subject", source.Subject, target.Subject},
		{"Date", source.Date, target.Date},
		{"Message-ID", source.MessageID, target.MessageID},
	} {
		if hc.s != hc.t {
			return MailContentDiff{
				Equal:  false,
				Kind:   "header",
				Reason: fmt.Sprintf("header %s differs", hc.name),
			}
		}
	}

	if len(source.TextParts) != len(target.TextParts) {
		return MailContentDiff{
			Equal:  false,
			Kind:   "text",
			Reason: fmt.Sprintf("text part count differs (%d vs %d)", len(source.TextParts), len(target.TextParts)),
		}
	}
	for i := range source.TextParts {
		sp, tp := source.TextParts[i], target.TextParts[i]
		if sp.MediaType != tp.MediaType || sp.Hash != tp.Hash {
			return MailContentDiff{
				Equal:  false,
				Kind:   "text",
				Reason: fmt.Sprintf("text part %d (%s) content differs", i+1, sp.MediaType),
			}
		}
	}

	if len(source.Attachments) != len(target.Attachments) {
		return MailContentDiff{
			Equal:  false,
			Kind:   "attachment",
			Reason: fmt.Sprintf("attachment count differs (%d vs %d)", len(source.Attachments), len(target.Attachments)),
		}
	}
	for i := range source.Attachments {
		sa, ta := source.Attachments[i], target.Attachments[i]
		if sa.MediaType != ta.MediaType || sa.Filename != ta.Filename || sa.Size != ta.Size || sa.Hash != ta.Hash {
			return MailContentDiff{
				Equal:  false,
				Kind:   "attachment",
				Reason: fmt.Sprintf("attachment %d (%s) content differs", i+1, sa.MediaType),
			}
		}
	}

	return MailContentDiff{Equal: true}
}

var errMailHeaderTooLarge = errors.New("mail header exceeds maximum size")

func readBoundedMIMEHeader(br *bufio.Reader) (textproto.MIMEHeader, error) {
	block, err := readMailHeaderBlock(br)
	if err != nil {
		return nil, err
	}
	hdr, err := parseMIMEHeader(block)
	if err != nil {
		return nil, err
	}
	return hdr, nil
}

var errLineTooLong = errors.New("line exceeds maximum size")

// readBoundedLine is br.ReadString('\n') for lines of up to limit bytes. A longer
// line returns errLineTooLong without being read completely.
func readBoundedLine(br *bufio.Reader, limit int) (string, error) {
	var line []byte
	for {
		part, err := br.ReadSlice('\n')
		if len(line)+len(part) > limit {
			return "", errLineTooLong
		}
		line = append(line, part...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return string(line), err
		}
	}
}

// readMailHeaderBlock reads up to and including the blank line after the header.
func readMailHeaderBlock(br *bufio.Reader) (string, error) {
	var hdrBuf strings.Builder
	for {
		line, err := readBoundedLine(br, maxMailHeaderBytes-hdrBuf.Len())
		if errors.Is(err, errLineTooLong) {
			return "", errMailHeaderTooLarge
		}
		hdrBuf.WriteString(line)
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			break
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				hdrBuf.WriteString("\r\n")
				break
			}
			return "", err
		}
	}
	return hdrBuf.String(), nil
}

// parseMIMEHeader returns the fields before a malformed line together with the
// error.
func parseMIMEHeader(block string) (textproto.MIMEHeader, error) {
	hdr, err := textproto.NewReader(bufio.NewReader(strings.NewReader(block))).ReadMIMEHeader()
	if hdr == nil {
		hdr = textproto.MIMEHeader{}
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return hdr, err
}

// mimeDigester collects the parts of one message.
type mimeDigester struct {
	out   *MailContentDigest
	parts int
	buf   []byte
}

func (d *mimeDigester) entity(hdr textproto.MIMEHeader, body io.Reader, depth int) error {
	if d.parts++; d.parts > maxMIMEParts {
		return errors.New("mime part count exceeded")
	}
	if depth > maxMIMEDepth {
		return errors.New("mime nesting depth exceeded")
	}

	mediaType := "text/plain"
	var params map[string]string
	if ct := strings.TrimSpace(hdr.Get("Content-Type")); ct != "" {
		if mt, p, err := mime.ParseMediaType(ct); err == nil {
			mediaType = strings.ToLower(strings.TrimSpace(mt))
			params = p
		}
	}

	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return errors.New("multipart entity missing boundary")
		}
		mr := multipart.NewReader(body, boundary)
		for {
			part, err := mr.NextRawPart()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("read multipart part: %w", err)
			}
			if err := d.entity(part.Header, part, depth+1); err != nil {
				_ = part.Close()
				return err
			}
			_ = part.Close()
		}
	}

	dispType := ""
	filename := ""
	if cd := strings.TrimSpace(hdr.Get("Content-Disposition")); cd != "" {
		if dt, dp, err := mime.ParseMediaType(cd); err == nil {
			dispType = strings.ToLower(strings.TrimSpace(dt))
			filename = strings.TrimSpace(dp["filename"])
		}
	}
	if filename == "" && params != nil {
		filename = strings.TrimSpace(params["name"])
	}
	if filename != "" {
		dec := new(mime.WordDecoder)
		if decoded, err := dec.DecodeHeader(filename); err == nil {
			filename = decoded
		}
		filename = strings.ToLower(strings.TrimSpace(filename))
	}

	decodedBody := decodeTransferEncoding(body, hdr.Get("Content-Transfer-Encoding"))
	isAttachment := dispType == "attachment" || filename != "" || !strings.HasPrefix(mediaType, "text/")

	h := sha256.New()
	var written int64
	var copyErr error
	if isAttachment {
		written, copyErr = io.CopyBuffer(h, decodedBody, d.buf)
	} else {
		norm := &crlfNormalizingWriter{dst: h}
		written, copyErr = io.CopyBuffer(norm, decodedBody, d.buf)
		if copyErr == nil {
			copyErr = norm.Flush()
		}
	}
	if copyErr != nil {
		return fmt.Errorf("hash mime part (%s): %w", mediaType, copyErr)
	}

	partDigest := MailPartDigest{
		MediaType: mediaType,
		Filename:  filename,
		Size:      written,
		Hash:      hex.EncodeToString(h.Sum(nil)),
	}
	if isAttachment {
		d.out.Attachments = append(d.out.Attachments, partDigest)
	} else {
		d.out.TextParts = append(d.out.TextParts, partDigest)
	}
	return nil
}

func decodeTransferEncoding(r io.Reader, encoding string) io.Reader {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, r)
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	default:
		return r
	}
}

// crlfNormalizingWriter streams bytes to dst while collapsing \r\n to \n so
// line-ending normalization by an IMAP server does not trigger false alarms.
type crlfNormalizingWriter struct {
	dst       io.Writer
	pendingCR bool
}

func (w *crlfNormalizingWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	out := make([]byte, 0, len(p)+1)
	for _, b := range p {
		if w.pendingCR {
			w.pendingCR = false
			if b == '\n' {
				out = append(out, '\n')
				continue
			}
			out = append(out, '\r')
		}
		if b == '\r' {
			w.pendingCR = true
			continue
		}
		out = append(out, b)
	}
	if len(out) > 0 {
		if _, err := w.dst.Write(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (w *crlfNormalizingWriter) Flush() error {
	if w.pendingCR {
		w.pendingCR = false
		_, err := w.dst.Write([]byte{'\r'})
		return err
	}
	return nil
}
