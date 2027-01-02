package restore

import (
	"context"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"backend/internal/imaptest"
	"backend/internal/storage"
)

func newGmailRestoreTargetFactory(srv *imaptest.Server, username, password string) func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
	return func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
		return storage.NewIMAPProviderWithTransport("imaps://imap.gmail.com:993", username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Addr())
		}, srv.CertPool())
	}
}

func gmailRestoreTestFixture() ([]string, []mailTestMessageSpec) {
	t1 := time.Date(2026, 3, 10, 9, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 3, 10, 10, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 3, 10, 11, 0, 0, 0, time.UTC)

	folders := []string{"INBOX", "Work", "Work/Projects", "[Gmail]", "[Gmail]/All Mail", "[Gmail]/Sent Mail"}
	msgs := []mailTestMessageSpec{
		{
			folder:     "/INBOX",
			relPath:    "INBOX/1-1.eml",
			body:       []byte("Message-ID: <gm-r1@gmail.test>\r\nDate: Tue, 10 Mar 2026 09:00:00 +0000\r\nFrom: alice@example.test\r\nSubject: Multi-label\r\n\r\nBody 1\r\n"),
			receivedAt: t1,
			flags:      []string{`\Seen`},
			labels:     []string{"Work", "Work/Projects", `\Inbox`},
			gmailMsgID: 1001,
			messageID:  "<gm-r1@gmail.test>",
			sender:     "alice@example.test",
			subject:    "Multi-label",
			sentDate:   "Tue, 10 Mar 2026 09:00:00 +0000",
		},
		{
			folder:     "/[Gmail]/All Mail",
			relPath:    "[Gmail]/All Mail/5-2.eml",
			body:       []byte("Message-ID: <gm-r2@gmail.test>\r\nDate: Tue, 10 Mar 2026 10:00:00 +0000\r\nFrom: bob@example.test\r\nSubject: Unlabeled archive\r\n\r\nBody 2\r\n"),
			receivedAt: t2,
			flags:      []string{`\Seen`},
			labels:     nil,
			gmailMsgID: 1002,
			messageID:  "<gm-r2@gmail.test>",
			sender:     "bob@example.test",
			subject:    "Unlabeled archive",
			sentDate:   "Tue, 10 Mar 2026 10:00:00 +0000",
		},
		{
			folder:     "/[Gmail]/Sent Mail",
			relPath:    "[Gmail]/Sent Mail/6-3.eml",
			body:       []byte("Message-ID: <gm-r3@gmail.test>\r\nDate: Tue, 10 Mar 2026 11:00:00 +0000\r\nFrom: carol@example.test\r\nSubject: Sent with label\r\n\r\nBody 3\r\n"),
			receivedAt: t3,
			flags:      []string{`\Seen`},
			labels:     []string{"Work", `\Sent`},
			gmailMsgID: 1003,
			messageID:  "<gm-r3@gmail.test>",
			sender:     "carol@example.test",
			subject:    "Sent with label",
			sentDate:   "Tue, 10 Mar 2026 11:00:00 +0000",
		},
	}
	return folders, msgs
}

func runAllRestoreItems(t *testing.T, coord *Coordinator) {
	t.Helper()
	ctx := context.Background()
	for {
		worked, err := coord.PollOnce(ctx)
		if err != nil {
			t.Fatalf("PollOnce: %v", err)
		}
		if !worked {
			return
		}
	}
}

func hasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if strings.HasPrefix(want, `\`) {
			if strings.EqualFold(l, want) {
				return true
			}
		} else if l == want {
			return true
		}
	}
	return false
}

func TestMailRestoreGmailToGmailOriginalFoldersStoresOnceWithAllLabels(t *testing.T) {
	folders, msgs := gmailRestoreTestFixture()

	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:          imaptest.ModeImplicitTLS,
		ServerNames:      []string{"imap.gmail.com"},
		Users:            map[string]string{"alice@gmail.com": "secret"},
		DefaultDelimiter: '/',
		GmailExtensions:  true,
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
			{Name: "[Gmail]", Delimiter: '/', UIDValidity: 2, Attrs: []string{`\Noselect`, `\HasChildren`}},
			{Name: "[Gmail]/All Mail", Delimiter: '/', UIDValidity: 3, Attrs: []string{`\All`}},
			{Name: "[Gmail]/Sent Mail", Delimiter: '/', UIDValidity: 4, Attrs: []string{`\Sent`}},
		},
	})

	repo, store := buildMailTestSnapshot(t, 1, "/", "secret", folders, msgs)
	store.runTarget.TargetProvider = "gmail"
	store.job.TargetProvider = "gmail"
	store.preview.TargetProvider = "gmail"
	store.preview.Status = "READY" // Focus on run execution.

	coord := mustNewTestCoordinator(t, Config{
		Store:         store,
		EncryptionKey: encryptedTestSecret,
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
			return repo, nil
		},
		RestoreTargetFactory: newGmailRestoreTargetFactory(tgtSrv, "alice@gmail.com", "secret"),
	})

	runAllRestoreItems(t, coord)

	// All 3 messages must appear ONCE in [Gmail]/All Mail.
	allMail := testMailboxMessages(tgtSrv, "[Gmail]/All Mail")
	if len(allMail) != 3 {
		t.Fatalf("[Gmail]/All Mail count = %d, want 3", len(allMail))
	}

	// M1 must be in INBOX, Work, Work/Projects with all 3 labels.
	if got := len(testMailboxMessages(tgtSrv, "INBOX")); got != 1 {
		t.Fatalf("INBOX count = %d, want 1", got)
	}
	if got := len(testMailboxMessages(tgtSrv, "Work")); got != 2 {
		t.Fatalf("Work count = %d, want 2 (M1 + M3)", got)
	}
	if got := len(testMailboxMessages(tgtSrv, "Work/Projects")); got != 1 {
		t.Fatalf("Work/Projects count = %d, want 1", got)
	}
	if got := len(testMailboxMessages(tgtSrv, "[Gmail]/Sent Mail")); got != 1 {
		t.Fatalf("[Gmail]/Sent Mail count = %d, want 1 (M3)", got)
	}

	// Verify exact labels on each message in [Gmail]/All Mail.
	bySubject := make(map[string]imaptest.Message, len(allMail))
	for _, m := range allMail {
		_, _, _, subj := storage.ParseMailHeaders(m.Body)
		bySubject[subj] = m
	}
	m1 := bySubject["Multi-label"]
	for _, want := range []string{`\Inbox`, "Work", "Work/Projects"} {
		if !hasLabel(m1.Labels, want) {
			t.Fatalf("M1 labels = %v, missing %q", m1.Labels, want)
		}
	}
	m2 := bySubject["Unlabeled archive"]
	if len(m2.Labels) != 0 {
		t.Fatalf("M2 (unlabeled) labels = %v, want empty", m2.Labels)
	}
	m3 := bySubject["Sent with label"]
	for _, want := range []string{`\Sent`, "Work"} {
		if !hasLabel(m3.Labels, want) {
			t.Fatalf("M3 labels = %v, missing %q", m3.Labels, want)
		}
	}
}

func TestMailRestoreGmailToGmailDatedFolderPlacesLabelsBelowIt(t *testing.T) {
	folders, msgs := gmailRestoreTestFixture()

	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:          imaptest.ModeImplicitTLS,
		ServerNames:      []string{"imap.gmail.com"},
		Users:            map[string]string{"alice@gmail.com": "secret"},
		DefaultDelimiter: '/',
		GmailExtensions:  true,
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
			{Name: "[Gmail]", Delimiter: '/', UIDValidity: 2, Attrs: []string{`\Noselect`, `\HasChildren`}},
			{Name: "[Gmail]/All Mail", Delimiter: '/', UIDValidity: 3, Attrs: []string{`\All`}},
			{Name: "[Gmail]/Sent Mail", Delimiter: '/', UIDValidity: 4, Attrs: []string{`\Sent`}},
		},
	})

	const datedRoot = "/Restored 2026-03-15"
	repo, store := buildMailTestSnapshot(t, 1, datedRoot, "secret", folders, msgs)
	store.runTarget.TargetProvider = "gmail"
	store.job.TargetProvider = "gmail"
	store.preview.TargetProvider = "gmail"
	store.preview.Status = "READY"

	coord := mustNewTestCoordinator(t, Config{
		Store:         store,
		EncryptionKey: encryptedTestSecret,
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
			return repo, nil
		},
		RestoreTargetFactory: newGmailRestoreTargetFactory(tgtSrv, "alice@gmail.com", "secret"),
	})

	runAllRestoreItems(t, coord)

	// Each message must still be stored ONCE in Gmail.
	allMail := testMailboxMessages(tgtSrv, "[Gmail]/All Mail")
	if len(allMail) != 3 {
		t.Fatalf("[Gmail]/All Mail count = %d, want 3", len(allMail))
	}

	// Root INBOX and [Gmail]/Sent Mail must stay untouched.
	if got := len(testMailboxMessages(tgtSrv, "INBOX")); got != 0 {
		t.Fatalf("root INBOX count = %d, want 0 (must not mix with current mail)", got)
	}
	if got := len(testMailboxMessages(tgtSrv, "[Gmail]/Sent Mail")); got != 0 {
		t.Fatalf("root [Gmail]/Sent Mail count = %d, want 0", got)
	}

	// No spurious dated [Gmail] container folder.
	if _, exists := tgtSrv.GetMailbox("Restored 2026-03-15/[Gmail]"); exists {
		t.Fatal("spurious Restored 2026-03-15/[Gmail] mailbox created")
	}
	if _, exists := tgtSrv.GetMailbox("Restored 2026-03-15/[Gmail]/All Mail"); exists {
		t.Fatal("spurious Restored 2026-03-15/[Gmail]/All Mail mailbox created")
	}

	bySubject := make(map[string]imaptest.Message, len(allMail))
	for _, m := range allMail {
		_, _, _, subj := storage.ParseMailHeaders(m.Body)
		bySubject[subj] = m
	}

	m1Labels := append([]string(nil), bySubject["Multi-label"].Labels...)
	slices.Sort(m1Labels)
	wantM1 := []string{
		"Restored 2026-03-15/INBOX",
		"Restored 2026-03-15/Work",
		"Restored 2026-03-15/Work/Projects",
	}
	if !slices.Equal(m1Labels, wantM1) {
		t.Fatalf("M1 labels = %v, want %v", m1Labels, wantM1)
	}

	m2Labels := append([]string(nil), bySubject["Unlabeled archive"].Labels...)
	slices.Sort(m2Labels)
	wantM2 := []string{"Restored 2026-03-15/Archive"}
	if !slices.Equal(m2Labels, wantM2) {
		t.Fatalf("M2 labels = %v, want %v", m2Labels, wantM2)
	}

	m3Labels := append([]string(nil), bySubject["Sent with label"].Labels...)
	slices.Sort(m3Labels)
	wantM3 := []string{
		"Restored 2026-03-15/Sent",
		"Restored 2026-03-15/Work",
	}
	if !slices.Equal(m3Labels, wantM3) {
		t.Fatalf("M3 labels = %v, want %v", m3Labels, wantM3)
	}
}

func newClassicIMAPRestoreTargetFactory(srv *imaptest.Server, username, password string) func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
	return func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
		return storage.NewIMAPProviderWithTransport("imaps://localhost:"+srv.Port(), username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Addr())
		}, srv.CertPool())
	}
}

func TestMailRestoreGmailToOtherMailboxStoresCopyPerLabelAndUnlabeledInArchive(t *testing.T) {
	folders, msgs := gmailRestoreTestFixture()

	t.Run("uses target special-use Archive and Sent folders when present", func(t *testing.T) {
		tgtSrv := imaptest.New(t, imaptest.Options{
			TLSMode:          imaptest.ModeImplicitTLS,
			Users:            map[string]string{"bob@example.test": "secret"},
			DefaultDelimiter: '/',
			Mailboxes: []imaptest.Mailbox{
				{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
				{Name: "Gesendete Objekte", Delimiter: '/', UIDValidity: 2, Attrs: []string{`\Sent`}},
				{Name: "Archiv", Delimiter: '/', UIDValidity: 3, Attrs: []string{`\Archive`}},
			},
		})

		repo, store := buildMailTestSnapshot(t, 1, "/", "secret", folders, msgs)
		store.preview.Status = "READY"

		coord := mustNewTestCoordinator(t, Config{
			Store:         store,
			EncryptionKey: encryptedTestSecret,
			RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
				return repo, nil
			},
			RestoreTargetFactory: newClassicIMAPRestoreTargetFactory(tgtSrv, "bob@example.test", "secret"),
		})

		runAllRestoreItems(t, coord)

		// M1 in INBOX, Work, Work/Projects
		if got := len(testMailboxMessages(tgtSrv, "INBOX")); got != 1 {
			t.Fatalf("INBOX count = %d, want 1 (M1)", got)
		}
		if got := len(testMailboxMessages(tgtSrv, "Work")); got != 2 {
			t.Fatalf("Work count = %d, want 2 (M1 + M3)", got)
		}
		if got := len(testMailboxMessages(tgtSrv, "Work/Projects")); got != 1 {
			t.Fatalf("Work/Projects count = %d, want 1 (M1)", got)
		}
		// M2 (unlabeled) in target's \Archive folder (Archiv)
		archivMsgs := testMailboxMessages(tgtSrv, "Archiv")
		if len(archivMsgs) != 1 {
			t.Fatalf("Archiv count = %d, want 1 (M2 unlabeled)", len(archivMsgs))
		}
		if _, _, _, subj := storage.ParseMailHeaders(archivMsgs[0].Body); subj != "Unlabeled archive" {
			t.Fatalf("Archiv message subject = %q, want %q", subj, "Unlabeled archive")
		}
		// M3 in target's \Sent folder (Gesendete Objekte) and Work
		if got := len(testMailboxMessages(tgtSrv, "Gesendete Objekte")); got != 1 {
			t.Fatalf("Gesendete Objekte count = %d, want 1 (M3)", got)
		}
		// No spurious [Gmail] folders on non-Gmail target.
		if _, exists := tgtSrv.GetMailbox("[Gmail]"); exists {
			t.Fatal("spurious [Gmail] folder created on non-Gmail target")
		}
		if _, exists := tgtSrv.GetMailbox("[Gmail]/All Mail"); exists {
			t.Fatal("spurious [Gmail]/All Mail folder created on non-Gmail target")
		}
	})

	t.Run("creates Archive and Sent folders when absent on target", func(t *testing.T) {
		tgtSrv := imaptest.New(t, imaptest.Options{
			TLSMode:          imaptest.ModeImplicitTLS,
			Users:            map[string]string{"bob@example.test": "secret"},
			DefaultDelimiter: '/',
			Mailboxes: []imaptest.Mailbox{
				{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
			},
		})

		repo, store := buildMailTestSnapshot(t, 1, "/", "secret", folders, msgs)
		store.preview.Status = "READY"

		coord := mustNewTestCoordinator(t, Config{
			Store:         store,
			EncryptionKey: encryptedTestSecret,
			RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
				return repo, nil
			},
			RestoreTargetFactory: newClassicIMAPRestoreTargetFactory(tgtSrv, "bob@example.test", "secret"),
		})

		runAllRestoreItems(t, coord)

		if got := len(testMailboxMessages(tgtSrv, "Archive")); got != 1 {
			t.Fatalf("Archive count = %d, want 1 (M2 unlabeled)", got)
		}
		if got := len(testMailboxMessages(tgtSrv, "Sent")); got != 1 {
			t.Fatalf("Sent count = %d, want 1 (M3)", got)
		}
		if got := len(testMailboxMessages(tgtSrv, "Work")); got != 2 {
			t.Fatalf("Work count = %d, want 2 (M1 + M3)", got)
		}
		if got := len(testMailboxMessages(tgtSrv, "Work/Projects")); got != 1 {
			t.Fatalf("Work/Projects count = %d, want 1 (M1)", got)
		}
		if got := len(testMailboxMessages(tgtSrv, "INBOX")); got != 1 {
			t.Fatalf("INBOX count = %d, want 1 (M1)", got)
		}
	})
}

func TestMailRestoreGmailToOtherMailboxDatedFolderPlacesLabelsBelowIt(t *testing.T) {
	folders, msgs := gmailRestoreTestFixture()

	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:          imaptest.ModeImplicitTLS,
		Users:            map[string]string{"bob@example.test": "secret"},
		DefaultDelimiter: '/',
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
		},
	})

	const datedRoot = "/Restored 2026-03-15"
	repo, store := buildMailTestSnapshot(t, 1, datedRoot, "secret", folders, msgs)
	store.preview.Status = "READY"

	coord := mustNewTestCoordinator(t, Config{
		Store:         store,
		EncryptionKey: encryptedTestSecret,
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
			return repo, nil
		},
		RestoreTargetFactory: newClassicIMAPRestoreTargetFactory(tgtSrv, "bob@example.test", "secret"),
	})

	runAllRestoreItems(t, coord)

	if got := len(testMailboxMessages(tgtSrv, "INBOX")); got != 0 {
		t.Fatalf("root INBOX count = %d, want 0", got)
	}
	if got := len(testMailboxMessages(tgtSrv, "Restored 2026-03-15/INBOX")); got != 1 {
		t.Fatalf("Restored 2026-03-15/INBOX count = %d, want 1 (M1)", got)
	}
	if got := len(testMailboxMessages(tgtSrv, "Restored 2026-03-15/Work")); got != 2 {
		t.Fatalf("Restored 2026-03-15/Work count = %d, want 2 (M1 + M3)", got)
	}
	if got := len(testMailboxMessages(tgtSrv, "Restored 2026-03-15/Work/Projects")); got != 1 {
		t.Fatalf("Restored 2026-03-15/Work/Projects count = %d, want 1 (M1)", got)
	}
	if got := len(testMailboxMessages(tgtSrv, "Restored 2026-03-15/Archive")); got != 1 {
		t.Fatalf("Restored 2026-03-15/Archive count = %d, want 1 (M2 unlabeled)", got)
	}
	if got := len(testMailboxMessages(tgtSrv, "Restored 2026-03-15/Sent")); got != 1 {
		t.Fatalf("Restored 2026-03-15/Sent count = %d, want 1 (M3)", got)
	}
	if _, exists := tgtSrv.GetMailbox("Restored 2026-03-15/[Gmail]"); exists {
		t.Fatal("spurious Restored 2026-03-15/[Gmail] folder created")
	}
	if _, exists := tgtSrv.GetMailbox("Restored 2026-03-15/[Gmail]/All Mail"); exists {
		t.Fatal("spurious Restored 2026-03-15/[Gmail]/All Mail folder created")
	}
}
