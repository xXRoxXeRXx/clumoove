package storage

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestProviderSupportsMailExportTarget(t *testing.T) {
	t.Parallel()

	allowed := []string{
		"nextcloud", "opencloud", "webdav", "dropbox", "google", "onedrive",
		"sharepoint", "hidrive", "smb", "s3", "sftp", "ftp", "magentacloud",
		"koofr", "local", "seafile", "mega", "box",
	}
	for _, p := range allowed {
		if !ProviderSupportsMailExportTarget(p) {
			t.Errorf("ProviderSupportsMailExportTarget(%q) = false, want true", p)
		}
		if !ProviderSupportsMailMigrationTarget(p) {
			t.Errorf("ProviderSupportsMailMigrationTarget(%q) = false, want true", p)
		}
	}

	rejectedExport := []string{"immich", "imap", "gmail", "outlook", "unknown", ""}
	for _, p := range rejectedExport {
		if ProviderSupportsMailExportTarget(p) {
			t.Errorf("ProviderSupportsMailExportTarget(%q) = true, want false", p)
		}
	}

	for _, p := range []string{"imap", "gmail", "outlook"} {
		if !ProviderSupportsMailMigrationTarget(p) {
			t.Errorf("ProviderSupportsMailMigrationTarget(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"immich", "unknown", ""} {
		if ProviderSupportsMailMigrationTarget(p) {
			t.Errorf("ProviderSupportsMailMigrationTarget(%q) = true, want false", p)
		}
	}
}

func TestMailExportShortID_StableAndDistinct(t *testing.T) {
	t.Parallel()

	q1 := MailDuplicateQuery{
		MessageID: "<msg-1@example.test>",
		Date:      "Wed, 15 Apr 2026 14:30:00 +0200",
		From:      "Alice <alice@example.test>",
		Subject:   "Quarterly Report",
		Size:      1024,
	}
	q1SameNormalized := MailDuplicateQuery{
		MessageID: " <MSG-1@EXAMPLE.TEST> ",
		Date:      "Wed, 15 Apr 2026 12:30:00 +0000",
		From:      "alice <alice@example.test>",
		Subject:   "  Quarterly   Report ",
		Size:      2048, // ignored when Message-ID is present
	}
	q2 := MailDuplicateQuery{
		MessageID: "<msg-2@example.test>",
		Date:      "Wed, 15 Apr 2026 14:30:00 +0200",
		From:      "Alice <alice@example.test>",
		Subject:   "Quarterly Report",
		Size:      1024,
	}

	id1 := MailExportShortID(q1)
	id1Again := MailExportShortID(q1SameNormalized)
	id2 := MailExportShortID(q2)

	if len(id1) != 8 {
		t.Fatalf("MailExportShortID len = %d (%q), want 8", len(id1), id1)
	}
	if id1 != id1Again {
		t.Errorf("MailExportShortID not stable across equivalent headers: %q vs %q", id1, id1Again)
	}
	if id1 == id2 {
		t.Errorf("MailExportShortID collided for distinct messages: %q", id1)
	}
}

func TestFormatMailExportFilename(t *testing.T) {
	t.Parallel()

	q := MailDuplicateQuery{
		MessageID: "<inv-42@example.test>",
		Date:      "Wed, 15 Apr 2026 14:30:00 +0000",
		From:      "billing@example.test",
		Subject:   "Invoice #42: Q1/2026",
		Size:      512,
	}
	shortID := MailExportShortID(q)
	receivedAt := time.Date(2026, 4, 15, 16, 30, 0, 0, time.FixedZone("CEST", 2*3600))

	got := FormatMailExportFilename(receivedAt, q.Date, q.Subject, q, "smb")
	wantPrefix := "2026-04-15_1430_"
	wantSuffix := "_" + shortID + ".eml"
	if !strings.HasPrefix(got, wantPrefix) {
		t.Errorf("got %q, want prefix %q", got, wantPrefix)
	}
	if !strings.HasSuffix(got, wantSuffix) {
		t.Errorf("got %q, want suffix %q", got, wantSuffix)
	}
	if strings.ContainsAny(got, `/\:*?"<>|`) {
		t.Errorf("got %q contains SMB-forbidden characters", got)
	}

	// Missing subject gets a usable fallback name.
	noSubj := FormatMailExportFilename(receivedAt, q.Date, "   \r\n\t ", q, "nextcloud")
	wantNoSubj := "2026-04-15_1430_no_subject_" + shortID + ".eml"
	if noSubj != wantNoSubj {
		t.Errorf("no-subject filename = %q, want %q", noSubj, wantNoSubj)
	}

	// Zero receivedAt falls back to parsed Date header.
	fromDate := FormatMailExportFilename(time.Time{}, "Wed, 15 Apr 2026 08:05:00 +0000", "Hello", q, "nextcloud")
	if !strings.HasPrefix(fromDate, "2026-04-15_0805_Hello_") {
		t.Errorf("fallback Date filename = %q, want prefix 2026-04-15_0805_Hello_", fromDate)
	}

	// Very long multibyte subject on byte-limited target (HiDrive: 255 bytes) preserves _<short id>.eml.
	longSubject := strings.Repeat("Übung ", 80)
	longName := FormatMailExportFilename(receivedAt, q.Date, longSubject, q, "hidrive")
	if len(longName) > 255 {
		t.Errorf("hidrive filename byte len = %d > 255: %q", len(longName), longName)
	}
	if !utf8.ValidString(longName) {
		t.Errorf("hidrive filename is not valid UTF-8: %q", longName)
	}
	if !strings.HasSuffix(longName, wantSuffix) {
		t.Errorf("hidrive truncated filename %q lost suffix %q", longName, wantSuffix)
	}
}
