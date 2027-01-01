package storage

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"backend/internal/imaptest"
)

func TestIMAPProviderReadsGmailExtensionsReadOnly(t *testing.T) {
	t.Parallel()
	raw := []byte("Message-ID: <gm1@example.test>\r\nDate: Mon, 02 Mar 2026 09:00:00 +0000\r\nFrom: alice@gmail.com\r\nSubject: Multi label\r\n\r\nHello Gmail\r\n")

	srv := imaptest.New(t, imaptest.Options{
		TLSMode:         imaptest.ModeImplicitTLS,
		ServerNames:     []string{"imap.gmail.com"},
		Users:           map[string]string{"alice@gmail.com": "secret"},
		GmailExtensions: true,
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				Delimiter:   '/',
				UIDValidity: 1,
				Messages: []imaptest.Message{
					{
						UID:          10,
						GmailMsgID:   1800000000000000001,
						Flags:        []string{`\Seen`, `\Flagged`},
						Labels:       []string{`\Inbox`, `\Starred`, `\Important`, "Work", "My Label", "Büro/2026"},
						InternalDate: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC),
						Body:         raw,
					},
				},
			},
			{
				Name:        "[Gmail]/All Mail",
				Delimiter:   '/',
				Attrs:       []string{`\All`},
				UIDValidity: 2,
				Messages: []imaptest.Message{
					{
						UID:          20,
						GmailMsgID:   1800000000000000001,
						Flags:        []string{`\Seen`, `\Flagged`},
						Labels:       []string{`\Inbox`, `\Starred`, `\Important`, "Work", "My Label", "Büro/2026"},
						InternalDate: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC),
						Body:         raw,
					},
				},
			},
		},
	})

	p := newTestGmailProvider(t, srv, "imaps://imap.gmail.com:993", "alice@gmail.com", "secret")
	ok, err := p.SupportsGmailLabels(context.Background())
	if err != nil || !ok {
		t.Fatalf("SupportsGmailLabels = (%v, %v), want (true, nil)", ok, err)
	}

	msgs, err := p.ListMailMessages(context.Background(), "/INBOX")
	if err != nil {
		t.Fatalf("ListMailMessages: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("len(msgs) = %d, want 1", len(msgs))
	}
	if msgs[0].GmailMsgID != 1800000000000000001 {
		t.Errorf("GmailMsgID = %d, want 1800000000000000001", msgs[0].GmailMsgID)
	}
	wantLabels := []string{`\Inbox`, `\Starred`, `\Important`, "Work", "My Label", "Büro/2026"}
	for _, want := range wantLabels {
		if !slices.Contains(msgs[0].Labels, want) {
			t.Errorf("Labels = %v, missing %q", msgs[0].Labels, want)
		}
	}
	if srv.HasMutatingCommands() {
		t.Fatalf("source received mutating commands: %v", srv.MutatingCommands())
	}

	// Non-Gmail server must report SupportsGmailLabels == false.
	plainSrv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"mail.example.test"},
		Users:       map[string]string{"bob": "secret"},
		Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/'}},
	})
	plain := newTestIMAPProvider(t, "imaps://"+plainSrv.Host()+":"+plainSrv.Port(), "bob", "secret", plainSrv)
	defer plain.Close()
	ok, err = plain.SupportsGmailLabels(context.Background())
	if err != nil || ok {
		t.Fatalf("plain SupportsGmailLabels = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestIMAPProviderAppliesGmailLabelsAndHandlesDisallowedSystemLabels(t *testing.T) {
	t.Parallel()
	raw := []byte("Message-ID: <gm2@example.test>\r\nDate: Mon, 02 Mar 2026 10:00:00 +0000\r\nFrom: bob@gmail.com\r\nSubject: Apply labels\r\n\r\nBody\r\n")

	srv := imaptest.New(t, imaptest.Options{
		TLSMode:               imaptest.ModeImplicitTLS,
		ServerNames:           []string{"imap.gmail.com"},
		Users:                 map[string]string{"bob@gmail.com": "secret"},
		GmailExtensions:       true,
		DisallowedGmailLabels: []string{`\Important`},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
			{Name: "[Gmail]/All Mail", Delimiter: '/', Attrs: []string{`\All`}, UIDValidity: 2},
			{Name: "[Gmail]/Starred", Delimiter: '/', Attrs: []string{`\Flagged`}, UIDValidity: 3},
			{Name: "[Gmail]/Important", Delimiter: '/', Attrs: []string{`\Important`}, UIDValidity: 4},
		},
	})

	p := newTestGmailProvider(t, srv, "imaps://imap.gmail.com:993", "bob@gmail.com", "secret")
	res, err := p.AppendMailMessage(context.Background(), "/INBOX", bytes.NewReader(raw), int64(len(raw)), MailAppendOptions{
		InternalDate: time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC),
		Flags:        []string{`\Seen`},
	})
	if err != nil {
		t.Fatalf("AppendMailMessage: %v", err)
	}

	applied, rejected, err := p.ApplyMailLabels(context.Background(), res.Mailbox, res.UIDValidity, res.UID, []string{"Work", `\Starred`, `\Important`, "Büro/2026"})
	if err != nil {
		t.Fatalf("ApplyMailLabels: %v", err)
	}
	for _, want := range []string{"Work", `\Starred`, "Büro/2026"} {
		if !slices.Contains(applied, want) {
			t.Errorf("applied = %v, missing %q", applied, want)
		}
	}
	if !slices.Contains(rejected, `\Important`) {
		t.Errorf("rejected = %v, want \\Important", rejected)
	}

	dup, err := p.FindMailDuplicateWithLabels(context.Background(), "/[Gmail]/All Mail", MailDuplicateQuery{
		MessageID: "<gm2@example.test>",
		Date:      "Mon, 02 Mar 2026 10:00:00 +0000",
		From:      "bob@gmail.com",
		Subject:   "Apply labels",
		Size:      int64(len(raw)),
	})
	if err != nil {
		t.Fatalf("FindMailDuplicateWithLabels: %v", err)
	}
	if !dup.Found {
		t.Fatalf("FindMailDuplicateWithLabels Found = false, want true")
	}
	for _, want := range []string{`\Inbox`, "Work", `\Starred`, "Büro/2026"} {
		if !slices.Contains(dup.Labels, want) {
			t.Errorf("dup.Labels = %v, missing %q", dup.Labels, want)
		}
	}
	if slices.Contains(dup.Labels, `\Important`) {
		t.Errorf("dup.Labels = %v, should not contain rejected \\Important", dup.Labels)
	}
}

func TestGmailSourceRulesIndependentOfTargetType(t *testing.T) {
	t.Parallel()
	msgs := []MailMessage{
		{UID: 1, GmailMsgID: 101, Labels: []string{`\Inbox`, "Work"}},
		{UID: 2, GmailMsgID: 102, Labels: []string{"Work"}},
		{UID: 3, GmailMsgID: 103, Labels: nil},
		{UID: 4, GmailMsgID: 104, Labels: []string{`\All`}},
		{UID: 5, GmailMsgID: 105, Labels: []string{`\Sent`}},
	}

	// In All Mail, only messages without any other label are included.
	allMailFiltered := FilterGmailSourceMessages(MailRoleAll, msgs)
	if len(allMailFiltered) != 2 || allMailFiltered[0].UID != 3 || allMailFiltered[1].UID != 4 {
		t.Fatalf("FilterGmailSourceMessages(MailRoleAll) = %+v, want UIDs 3 and 4 only", allMailFiltered)
	}

	// In a regular or label folder, all messages are included.
	workFiltered := FilterGmailSourceMessages("", msgs)
	if len(workFiltered) != len(msgs) {
		t.Fatalf("FilterGmailSourceMessages(regular) len = %d, want %d", len(workFiltered), len(msgs))
	}

	// GmailLabelForFolder maps special roles and user folders cleanly.
	if got := GmailLabelForFolder("/INBOX", MailRoleInbox); got != `\Inbox` {
		t.Errorf("GmailLabelForFolder(INBOX) = %q, want \\Inbox", got)
	}
	if got := GmailLabelForFolder("/[Gmail]/Starred", MailRoleFlagged); got != `\Starred` {
		t.Errorf("GmailLabelForFolder(Starred) = %q, want \\Starred", got)
	}
	if got := GmailLabelForFolder("/[Gmail]/Important", MailRoleImportant); got != `\Important` {
		t.Errorf("GmailLabelForFolder(Important) = %q, want \\Important", got)
	}
	if got := GmailLabelForFolder("/[Gmail]/All Mail", MailRoleAll); got != "" {
		t.Errorf("GmailLabelForFolder(All Mail) = %q, want empty", got)
	}
	if got := GmailLabelForFolder("/Work/Projects", ""); got != "Work/Projects" {
		t.Errorf("GmailLabelForFolder(Work/Projects) = %q, want Work/Projects", got)
	}

	// MissingGmailLabels detects missing system and user labels.
	missing := MissingGmailLabels(
		[]string{`\Inbox`, "Work", `\Starred`, `\Important`},
		[]string{`\inbox`, "Work"},
	)
	if !slices.Equal(missing, []string{`\Starred`, `\Important`}) {
		t.Errorf("MissingGmailLabels = %v, want [\\Starred \\Important]", missing)
	}
}

func TestBuildDefaultMailFolderMappingForGmailAllMail(t *testing.T) {
	t.Parallel()
	gmailSource := []MailFolder{
		{Path: "/INBOX", Name: "INBOX", Role: MailRoleInbox},
		{Path: "/[Gmail]/All Mail", Name: "All Mail", SpecialUse: "all", Role: MailRoleAll},
		{Path: "/[Gmail]/Sent Mail", Name: "Sent Mail", SpecialUse: "sent", Role: MailRoleSent},
		{Path: "/[Gmail]/Starred", Name: "Starred", SpecialUse: "flagged", Role: MailRoleFlagged},
		{Path: "/[Gmail]/Important", Name: "Important", SpecialUse: "important", Role: MailRoleImportant},
		{Path: "/[Gmail]/Spam", Name: "Spam", SpecialUse: "junk", Role: MailRoleJunk},
		{Path: "/[Gmail]/Trash", Name: "Trash", SpecialUse: "trash", Role: MailRoleTrash},
		{Path: "/Work", Name: "Work"},
	}

	// 1. Target has an existing archive folder (/Archiv) -> All Mail maps to /Archiv.
	targetWithArchive := []MailFolder{
		{Path: "/INBOX", Name: "INBOX", Role: MailRoleInbox},
		{Path: "/Archiv", Name: "Archiv", SpecialUse: "archive", Role: MailRoleArchive},
		{Path: "/Gesendet", Name: "Gesendet", SpecialUse: "sent", Role: MailRoleSent},
	}
	m1, sel1 := BuildDefaultMailFolderMapping(gmailSource, targetWithArchive)
	if m1["/[Gmail]/All Mail"] != "/Archiv" {
		t.Errorf("target with archive: All Mail mapped to %q, want /Archiv", m1["/[Gmail]/All Mail"])
	}
	if !slices.Contains(sel1, "/[Gmail]/All Mail") {
		t.Errorf("All Mail should be selected by default, got %v", sel1)
	}

	// 2. Target has NO archive folder -> All Mail maps to /Archive (created on target).
	targetNoArchive := []MailFolder{
		{Path: "/INBOX", Name: "INBOX", Role: MailRoleInbox},
		{Path: "/Sent", Name: "Sent", SpecialUse: "sent", Role: MailRoleSent},
	}
	m2, _ := BuildDefaultMailFolderMapping(gmailSource, targetNoArchive)
	if m2["/[Gmail]/All Mail"] != "/Archive" {
		t.Errorf("target without archive: All Mail mapped to %q, want /Archive", m2["/[Gmail]/All Mail"])
	}

	// 3. Target is Gmail (has \All folder) -> All Mail maps to target's \All folder.
	targetGmail := []MailFolder{
		{Path: "/INBOX", Name: "INBOX", Role: MailRoleInbox},
		{Path: "/[Gmail]/All Mail", Name: "All Mail", SpecialUse: "all", Role: MailRoleAll},
		{Path: "/[Gmail]/Sent Mail", Name: "Sent Mail", SpecialUse: "sent", Role: MailRoleSent},
		{Path: "/[Gmail]/Starred", Name: "Starred", SpecialUse: "flagged", Role: MailRoleFlagged},
		{Path: "/[Gmail]/Important", Name: "Important", SpecialUse: "important", Role: MailRoleImportant},
	}
	m3, _ := BuildDefaultMailFolderMapping(gmailSource, targetGmail)
	if m3["/[Gmail]/All Mail"] != "/[Gmail]/All Mail" {
		t.Errorf("gmail target: All Mail mapped to %q, want /[Gmail]/All Mail", m3["/[Gmail]/All Mail"])
	}
}
