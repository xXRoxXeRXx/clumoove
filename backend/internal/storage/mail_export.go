package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const mailExportNoSubject = "no_subject"

// MailExportShortID returns a stable, 8-character lowercase hex identifier for
// a message derived from its normalized duplicate-identity fields. Repeated
// runs and catch-up runs produce the same short ID for the same message even
// when UIDVALIDITY changes.
func MailExportShortID(q MailDuplicateQuery) string {
	h := sha256.New()
	writePart := func(v string) {
		_, _ = h.Write([]byte(v))
		_, _ = h.Write([]byte{0})
	}
	msgID := normalizeMailMessageID(q.MessageID)
	writePart(msgID)
	writePart(normalizeMailDate(q.Date))
	writePart(normalizeMailHeaderValue(q.From))
	writePart(normalizeMailHeaderValue(q.Subject))
	if msgID == "" {
		writePart(fmt.Sprintf("%d", q.Size))
	}
	return hex.EncodeToString(h.Sum(nil))[:8]
}

// FormatMailExportFilename builds the `.eml` filename for an exported message:
//
//	YYYY-MM-DD_HHMM_<subject>_<short id>.eml
//
// It respects the target provider's filename rules (forbidden characters,
// unsupported Unicode symbols, and rune/byte length limits) while always
// preserving the leading timestamp and trailing `_<short id>.eml` suffix.
func FormatMailExportFilename(receivedAt time.Time, mailDate, subject string, dupQuery MailDuplicateQuery, targetProvider string) string {
	ts := formatMailExportTimestamp(receivedAt, mailDate)
	shortID := MailExportShortID(dupQuery)
	prefix := ts + "_"
	suffix := "_" + shortID + ".eml"

	rules, _ := NameRulesFor(targetProvider)
	cleaned := cleanMailExportSubject(subject, rules)
	if cleaned == "" {
		cleaned = mailExportNoSubject
	}

	maxSubjectLen := rules.MaxNameLength - len(prefix) - len(suffix)
	if maxSubjectLen < 1 {
		maxSubjectLen = 1
	}
	cleaned = truncateMailExportSubject(cleaned, maxSubjectLen, rules.NameLengthUnit)
	cleaned = strings.TrimRight(cleaned, " ._")
	if cleaned == "" {
		cleaned = mailExportNoSubject
		cleaned = truncateMailExportSubject(cleaned, maxSubjectLen, rules.NameLengthUnit)
	}

	return prefix + cleaned + suffix
}

func formatMailExportTimestamp(receivedAt time.Time, mailDate string) string {
	if !receivedAt.IsZero() {
		return receivedAt.UTC().Format("2006-01-02_1504")
	}
	if parsed, ok := parseMailDate(mailDate); ok {
		return parsed.UTC().Format("2006-01-02_1504")
	}
	return "0000-00-00_0000"
}

func parseMailDate(v string) (time.Time, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, false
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
			return t, true
		}
	}
	return time.Time{}, false
}

func cleanMailExportSubject(subject string, rules NameRules) string {
	forbidden := make(map[rune]bool, len(rules.ForbiddenChars)+2)
	// Path separators can never appear inside a filename segment.
	forbidden['/'] = true
	forbidden['\\'] = true
	for _, r := range rules.ForbiddenChars {
		forbidden[r] = true
	}

	var b strings.Builder
	b.Grow(len(subject))
	replacedSymbol := false
	for _, r := range subject {
		if unicode.IsControl(r) {
			b.WriteRune(' ')
			replacedSymbol = false
			continue
		}
		if forbidden[r] {
			b.WriteRune('_')
			replacedSymbol = false
			continue
		}
		if rules.ReplaceUnicodeSymbols {
			if unicode.Is(unicode.So, r) {
				b.WriteRune('_')
				replacedSymbol = true
				continue
			}
			if replacedSymbol && (unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Cf, r)) {
				continue
			}
		}
		b.WriteRune(r)
		replacedSymbol = false
	}

	collapsed := strings.Join(strings.Fields(b.String()), " ")
	collapsed = strings.Trim(collapsed, " ")
	if rules.TrimWindowsTrailing {
		collapsed = strings.TrimRight(collapsed, " .")
	}
	return collapsed
}

func truncateMailExportSubject(s string, maxLen int, unit LengthUnit) string {
	if maxLen <= 0 {
		return ""
	}
	if unit != LengthUnitBytes {
		runes := []rune(s)
		if len(runes) > maxLen {
			return string(runes[:maxLen])
		}
		return s
	}
	if len(s) <= maxLen {
		return s
	}
	end := maxLen
	for end > 0 && end < len(s) && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
