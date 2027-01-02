package processor

import (
	"context"
	"database/sql"
	"net"
	"slices"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/indexer"
	"backend/internal/storage"
)

func newTestGmailClientForServer(t *testing.T, srv *imaptest.Server, username, password string) *storage.IMAPProvider {
	t.Helper()
	p, err := storage.NewIMAPProviderWithTransport("imaps://imap.gmail.com:993", username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, srv.Addr())
	}, srv.CertPool())
	if err != nil {
		t.Fatalf("newTestGmailClientForServer: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func gmailSourceFactoryForServer(srv *imaptest.Server) indexer.SourceFactoryFunc {
	return func(_ context.Context, _ string, _, username, password string, _ ...storage.ProviderOption) (indexer.IndexSource, error) {
		p, err := storage.NewIMAPProviderWithTransport("imaps://imap.gmail.com:993", username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Addr())
		}, srv.CertPool())
		if err != nil {
			return nil, err
		}
		return p, nil
	}
}

func TestGmailToOtherMailboxLabelsAndArchiveAndRepeat(t *testing.T) {
	rawM1 := []byte("Message-ID: <m1@gmail.test>\r\nDate: Mon, 02 Mar 2026 09:00:00 +0000\r\nFrom: a@example.test\r\nSubject: Multi-label message\r\n\r\nBody M1\r\n")
	rawM2 := []byte("Message-ID: <m2@gmail.test>\r\nDate: Mon, 02 Mar 2026 10:00:00 +0000\r\nFrom: b@example.test\r\nSubject: Archived without label\r\n\r\nBody M2\r\n")
	rawM3 := []byte("Message-ID: <m3@gmail.test>\r\nDate: Mon, 02 Mar 2026 11:00:00 +0000\r\nFrom: c@example.test\r\nSubject: Archived with Work label\r\n\r\nBody M3\r\n")

	m1Labels := []string{`\Inbox`, "Work", "Work/Projects", "Receipts"}
	m3Labels := []string{"Work"}

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:         imaptest.ModeImplicitTLS,
		ServerNames:     []string{"imap.gmail.com"},
		Users:           map[string]string{"alice@gmail.com": "secret"},
		GmailExtensions: true,
		Mailboxes: []imaptest.Mailbox{
			{
				Name: "INBOX", Delimiter: '/', UIDValidity: 1,
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 1001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC), Body: rawM1},
				},
			},
			{
				Name: "Work", Delimiter: '/', UIDValidity: 2, Attrs: []string{`\HasChildren`},
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 1001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC), Body: rawM1},
					{UID: 2, GmailMsgID: 1003, Flags: []string{`\Seen`}, Labels: m3Labels, InternalDate: time.Date(2026, 3, 2, 11, 0, 0, 0, time.UTC), Body: rawM3},
				},
			},
			{
				Name: "Work/Projects", Delimiter: '/', UIDValidity: 3,
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 1001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC), Body: rawM1},
				},
			},
			{
				Name: "Receipts", Delimiter: '/', UIDValidity: 4,
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 1001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC), Body: rawM1},
				},
			},
			{
				Name: "[Gmail]", Delimiter: '/', UIDValidity: 5, Attrs: []string{`\Noselect`, `\HasChildren`},
			},
			{
				Name: "[Gmail]/All Mail", Delimiter: '/', UIDValidity: 6, Attrs: []string{`\All`},
				Messages: []imaptest.Message{
					{UID: 1, GmailMsgID: 1001, Flags: []string{`\Seen`}, Labels: m1Labels, InternalDate: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC), Body: rawM1},
					{UID: 2, GmailMsgID: 1002, Flags: []string{`\Seen`}, Labels: nil, InternalDate: time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC), Body: rawM2},
					{UID: 3, GmailMsgID: 1003, Flags: []string{`\Seen`}, Labels: m3Labels, InternalDate: time.Date(2026, 3, 2, 11, 0, 0, 0, time.UTC), Body: rawM3},
				},
			},
		},
	})

	// Target classic IMAP server has NO Archive folder initially.
	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:          imaptest.ModeImplicitTLS,
		ServerNames:      []string{"tgt.example.test"},
		Users:            map[string]string{"bob@example.test": "secret"},
		DefaultDelimiter: '/',
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
		},
	})

	srcClient := newTestGmailClientForServer(t, srcSrv, "alice@gmail.com", "secret")
	tgtClient := newTestIMAPClientForServer(t, tgtSrv, "tgt.example.test", "bob@example.test", "secret")

	srcFolders, err := srcClient.ListMailFolders(context.Background())
	if err != nil {
		t.Fatalf("ListMailFolders(src): %v", err)
	}
	tgtFolders, err := tgtClient.ListMailFolders(context.Background())
	if err != nil {
		t.Fatalf("ListMailFolders(tgt): %v", err)
	}
	mapping, _ := storage.BuildDefaultMailFolderMapping(srcFolders, tgtFolders)

	encKey := "0123456789abcdef0123456789abcdef"
	encPass, _ := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))

	runMigration := func(migID string) {
		store := &memMailWorkflowStore{
			mig: &db.Migration{
				ID:                      migID,
				UserID:                  sql.NullString{String: "user-1", Valid: true},
				SourceProvider:          "gmail",
				TargetProvider:          "imap",
				SourceURL:               "imaps://imap.gmail.com:993",
				SourceUsername:          "alice@gmail.com",
				SourcePasswordEncrypted: encPass,
				Status:                  "INDEXING",
				ConflictStrategy:        "SKIP",
				Threads:                 4,
				DiscoveryGeneration:     1,
				// Select INBOX, Work, Work/Projects, and All Mail; omit Receipts.
				SelectedMails:     db.StringArray{"/INBOX", "/Work", "/Work/Projects", "/[Gmail]/All Mail"},
				MailFolderMapping: db.StringMap(mapping),
			},
		}
		idx, _ := indexer.NewIndexer(indexer.Config{
			Migrations:    store,
			EncryptionKey: encKey,
			Timeout:       time.Minute,
			SourceFactory: gmailSourceFactoryForServer(srcSrv),
		})
		idx.Start(context.Background(), store.mig.ID)

		proc, _ := NewProcessor(Config{
			Migrations:    store,
			Tasks:         store,
			WorkerID:      "worker-test",
			SecretKey:     encKey,
			MaxThreads:    4,
			ProviderSlots: make(chan struct{}, 4),
		})
		runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)
	}

	// Run 1
	runMigration("mig-gmail-to-imap-1")

	checkTarget := func(runLabel string) {
		t.Helper()
		inbox, _ := tgtSrv.GetMailbox("INBOX")
		if len(inbox.Messages) != 1 {
			t.Errorf("%s: target INBOX messages = %d, want 1", runLabel, len(inbox.Messages))
		}
		work, ok := tgtSrv.GetMailbox("Work")
		if !ok || len(work.Messages) != 2 {
			t.Errorf("%s: target Work ok=%v messages=%d, want 2 (M1 and M3)", runLabel, ok, len(work.Messages))
		}
		projects, ok := tgtSrv.GetMailbox("Work/Projects")
		if !ok || len(projects.Messages) != 1 {
			t.Errorf("%s: target Work/Projects ok=%v messages=%d, want 1 (M1)", runLabel, ok, len(projects.Messages))
		}
		if _, exists := tgtSrv.GetMailbox("Receipts"); exists {
			t.Errorf("%s: unselected folder Receipts should not be created on target", runLabel)
		}
		archive, ok := tgtSrv.GetMailbox("Archive")
		if !ok {
			t.Fatalf("%s: target Archive folder was not created", runLabel)
		}
		if len(archive.Messages) != 1 {
			t.Fatalf("%s: target Archive messages = %d, want 1 (only label-less M2)", runLabel, len(archive.Messages))
		}
		msgID, _, _, _ := storage.ParseMailHeaders(archive.Messages[0].Body)
		if msgID != "<m2@gmail.test>" {
			t.Errorf("%s: target Archive message = %q, want <m2@gmail.test>", runLabel, msgID)
		}
	}

	checkTarget("run1")

	// Run 2 (repeated migration must create zero duplicates)
	runMigration("mig-gmail-to-imap-2")
	checkTarget("run2")

	if srcSrv.HasMutatingCommands() {
		t.Fatalf("source received mutating commands: %v", srcSrv.MutatingCommands())
	}
}

func countIMAPCommands(srv *imaptest.Server, name string) int {
	n := 0
	for _, c := range srv.Commands() {
		if c.Name == name {
			n++
		}
	}
	return n
}

func TestGmailToGmailTransfersOnceWithAllSelectedLabelsAndIdempotentRepeat(t *testing.T) {
	rawM1 := []byte("Message-ID: <g2g-1@gmail.test>\r\nDate: Mon, 02 Mar 2026 09:00:00 +0000\r\nFrom: a@example.test\r\nSubject: Multi-label Gmail\r\n\r\nBody 1\r\n")
	rawM2 := []byte("Message-ID: <g2g-2@gmail.test>\r\nDate: Mon, 02 Mar 2026 10:00:00 +0000\r\nFrom: b@example.test\r\nSubject: Archived Gmail\r\n\r\nBody 2\r\n")

	m1Labels := []string{`\Inbox`, "Work", "Work/Projects", "Receipts", `\Starred`, `\Important`}
	m1Msg := func(uid uint32) imaptest.Message {
		return imaptest.Message{
			UID:          uid,
			GmailMsgID:   2001,
			Flags:        []string{`\Seen`, `\Flagged`},
			Labels:       m1Labels,
			InternalDate: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC),
			Body:         rawM1,
		}
	}
	m2Msg := imaptest.Message{
		UID:          2,
		GmailMsgID:   2002,
		Flags:        []string{`\Seen`},
		Labels:       nil,
		InternalDate: time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC),
		Body:         rawM2,
	}

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:         imaptest.ModeImplicitTLS,
		ServerNames:     []string{"imap.gmail.com"},
		Users:           map[string]string{"alice@gmail.com": "secret"},
		GmailExtensions: true,
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1, Messages: []imaptest.Message{m1Msg(1)}},
			{Name: "Work", Delimiter: '/', UIDValidity: 2, Attrs: []string{`\HasChildren`}, Messages: []imaptest.Message{m1Msg(1)}},
			{Name: "Work/Projects", Delimiter: '/', UIDValidity: 3, Messages: []imaptest.Message{m1Msg(1)}},
			{Name: "Receipts", Delimiter: '/', UIDValidity: 4, Messages: []imaptest.Message{m1Msg(1)}},
			{Name: "[Gmail]", Delimiter: '/', UIDValidity: 5, Attrs: []string{`\Noselect`, `\HasChildren`}},
			{Name: "[Gmail]/Starred", Delimiter: '/', UIDValidity: 6, Attrs: []string{`\Flagged`}, Messages: []imaptest.Message{m1Msg(1)}},
			{Name: "[Gmail]/Important", Delimiter: '/', UIDValidity: 7, Attrs: []string{`\Important`}, Messages: []imaptest.Message{m1Msg(1)}},
			{Name: "[Gmail]/All Mail", Delimiter: '/', UIDValidity: 8, Attrs: []string{`\All`}, Messages: []imaptest.Message{m1Msg(1), m2Msg}},
		},
	})

	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:         imaptest.ModeImplicitTLS,
		ServerNames:     []string{"imap.gmail.com"},
		Users:           map[string]string{"bob@gmail.com": "secret"},
		GmailExtensions: true,
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
			{Name: "[Gmail]", Delimiter: '/', UIDValidity: 2, Attrs: []string{`\Noselect`, `\HasChildren`}},
			{Name: "[Gmail]/All Mail", Delimiter: '/', UIDValidity: 3, Attrs: []string{`\All`}},
			{Name: "[Gmail]/Starred", Delimiter: '/', UIDValidity: 4, Attrs: []string{`\Flagged`}},
			{Name: "[Gmail]/Important", Delimiter: '/', UIDValidity: 5, Attrs: []string{`\Important`}},
		},
	})

	srcClient := newTestGmailClientForServer(t, srcSrv, "alice@gmail.com", "secret")
	tgtClient := newTestGmailClientForServer(t, tgtSrv, "bob@gmail.com", "secret")

	srcFolders, _ := srcClient.ListMailFolders(context.Background())
	tgtFolders, _ := tgtClient.ListMailFolders(context.Background())
	mapping, _ := storage.BuildDefaultMailFolderMapping(srcFolders, tgtFolders)

	encKey := "0123456789abcdef0123456789abcdef"
	encPass, _ := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))

	runMigration := func(migID string, selected []string) {
		store := &memMailWorkflowStore{
			mig: &db.Migration{
				ID:                      migID,
				UserID:                  sql.NullString{String: "user-1", Valid: true},
				SourceProvider:          "gmail",
				TargetProvider:          "gmail",
				SourceURL:               "imaps://imap.gmail.com:993",
				SourceUsername:          "alice@gmail.com",
				SourcePasswordEncrypted: encPass,
				Status:                  "INDEXING",
				ConflictStrategy:        "SKIP",
				Threads:                 4,
				DiscoveryGeneration:     1,
				SelectedMails:           db.StringArray(selected),
				MailFolderMapping:       db.StringMap(mapping),
			},
		}
		idx, _ := indexer.NewIndexer(indexer.Config{
			Migrations:    store,
			EncryptionKey: encKey,
			Timeout:       time.Minute,
			SourceFactory: gmailSourceFactoryForServer(srcSrv),
		})
		idx.Start(context.Background(), store.mig.ID)

		proc, _ := NewProcessor(Config{
			Migrations:    store,
			Tasks:         store,
			WorkerID:      "worker-test",
			SecretKey:     encKey,
			MaxThreads:    4,
			ProviderSlots: make(chan struct{}, 4),
		})
		runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)
	}

	selected1 := []string{"/INBOX", "/Work", "/Work/Projects", "/[Gmail]/Starred", "/[Gmail]/Important", "/[Gmail]/All Mail"}
	runMigration("mig-g2g-1", selected1)

	// Each unique message must have been APPENDed exactly once (2 total: M1 + M2).
	if got := countIMAPCommands(tgtSrv, "APPEND"); got != 2 {
		t.Fatalf("run1 target APPEND count = %d, want 2 (one per unique message)", got)
	}

	findInAllMail := func(wantMsgID string) imaptest.Message {
		t.Helper()
		allMail, ok := tgtSrv.GetMailbox("[Gmail]/All Mail")
		if !ok {
			t.Fatal("target missing [Gmail]/All Mail")
		}
		for _, m := range allMail.Messages {
			id, _, _, _ := storage.ParseMailHeaders(m.Body)
			if id == wantMsgID {
				return m
			}
		}
		t.Fatalf("message %s not found in target [Gmail]/All Mail", wantMsgID)
		return imaptest.Message{}
	}

	allMail, _ := tgtSrv.GetMailbox("[Gmail]/All Mail")
	if len(allMail.Messages) != 2 {
		t.Fatalf("run1 target All Mail count = %d, want 2", len(allMail.Messages))
	}

	gotM1 := findInAllMail("<g2g-1@gmail.test>")
	for _, want := range []string{`\Inbox`, "Work", "Work/Projects", `\Starred`, `\Important`} {
		if !slices.Contains(gotM1.Labels, want) {
			t.Errorf("run1 M1 labels = %v, missing %q", gotM1.Labels, want)
		}
	}
	if slices.Contains(gotM1.Labels, "Receipts") {
		t.Errorf("run1 M1 labels = %v, should not include unselected Receipts", gotM1.Labels)
	}

	gotM2 := findInAllMail("<g2g-2@gmail.test>")
	if len(gotM2.Labels) != 0 {
		t.Errorf("run1 archived M2 labels = %v, want empty", gotM2.Labels)
	}

	// Run 2: repeat with identical selection -> zero new APPENDs, zero duplicates.
	runMigration("mig-g2g-2", selected1)
	if got := countIMAPCommands(tgtSrv, "APPEND"); got != 2 {
		t.Fatalf("run2 target APPEND count = %d, want 2 (no duplicate APPENDs)", got)
	}

	// Run 3: repeat with newly selected "Receipts" label -> still zero new APPENDs,
	// AND missing "Receipts" label is applied to existing M1!
	selected3 := append(append([]string(nil), selected1...), "/Receipts")
	runMigration("mig-g2g-3", selected3)
	if got := countIMAPCommands(tgtSrv, "APPEND"); got != 2 {
		t.Fatalf("run3 target APPEND count = %d, want 2 (no duplicate APPENDs when backfilling labels)", got)
	}
	gotM1After := findInAllMail("<g2g-1@gmail.test>")
	if !slices.Contains(gotM1After.Labels, "Receipts") {
		t.Errorf("run3 M1 labels = %v, want Receipts backfilled without duplicating message", gotM1After.Labels)
	}

	if srcSrv.HasMutatingCommands() {
		t.Fatalf("source received mutating commands: %v", srcSrv.MutatingCommands())
	}
}

func TestGmailToGmailAllowsDisallowedSystemLabelToBeSkippedGracefully(t *testing.T) {
	rawM1 := []byte("Message-ID: <g2g-sys@gmail.test>\r\nDate: Mon, 02 Mar 2026 09:00:00 +0000\r\nFrom: a@example.test\r\nSubject: System labels\r\n\r\nBody\r\n")
	m1 := imaptest.Message{
		UID:          1,
		GmailMsgID:   3001,
		Flags:        []string{`\Seen`, `\Flagged`},
		Labels:       []string{`\Inbox`, "Work", `\Starred`, `\Important`},
		InternalDate: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC),
		Body:         rawM1,
	}

	srcSrv := imaptest.New(t, imaptest.Options{
		TLSMode:         imaptest.ModeImplicitTLS,
		ServerNames:     []string{"imap.gmail.com"},
		Users:           map[string]string{"alice@gmail.com": "secret"},
		GmailExtensions: true,
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1, Messages: []imaptest.Message{m1}},
			{Name: "Work", Delimiter: '/', UIDValidity: 2, Messages: []imaptest.Message{m1}},
			{Name: "[Gmail]", Delimiter: '/', UIDValidity: 3, Attrs: []string{`\Noselect`, `\HasChildren`}},
			{Name: "[Gmail]/Starred", Delimiter: '/', UIDValidity: 4, Attrs: []string{`\Flagged`}, Messages: []imaptest.Message{m1}},
			{Name: "[Gmail]/Important", Delimiter: '/', UIDValidity: 5, Attrs: []string{`\Important`}, Messages: []imaptest.Message{m1}},
		},
	})

	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:               imaptest.ModeImplicitTLS,
		ServerNames:           []string{"imap.gmail.com"},
		Users:                 map[string]string{"bob@gmail.com": "secret"},
		GmailExtensions:       true,
		DisallowedGmailLabels: []string{`\Important`},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', UIDValidity: 1},
			{Name: "[Gmail]", Delimiter: '/', UIDValidity: 2, Attrs: []string{`\Noselect`, `\HasChildren`}},
			{Name: "[Gmail]/All Mail", Delimiter: '/', UIDValidity: 3, Attrs: []string{`\All`}},
			{Name: "[Gmail]/Starred", Delimiter: '/', UIDValidity: 4, Attrs: []string{`\Flagged`}},
			{Name: "[Gmail]/Important", Delimiter: '/', UIDValidity: 5, Attrs: []string{`\Important`}},
		},
	})

	srcClient := newTestGmailClientForServer(t, srcSrv, "alice@gmail.com", "secret")
	tgtClient := newTestGmailClientForServer(t, tgtSrv, "bob@gmail.com", "secret")
	srcFolders, _ := srcClient.ListMailFolders(context.Background())
	tgtFolders, _ := tgtClient.ListMailFolders(context.Background())
	mapping, _ := storage.BuildDefaultMailFolderMapping(srcFolders, tgtFolders)

	encKey := "0123456789abcdef0123456789abcdef"
	encPass, _ := crypto.EncryptWithDomain("secret", encKey, crypto.ConnectionCredentialDomain(false))

	store := &memMailWorkflowStore{
		mig: &db.Migration{
			ID:                      "mig-g2g-sys",
			UserID:                  sql.NullString{String: "user-1", Valid: true},
			SourceProvider:          "gmail",
			TargetProvider:          "gmail",
			SourceURL:               "imaps://imap.gmail.com:993",
			SourceUsername:          "alice@gmail.com",
			SourcePasswordEncrypted: encPass,
			Status:                  "INDEXING",
			ConflictStrategy:        "SKIP",
			Threads:                 4,
			DiscoveryGeneration:     1,
			SelectedMails:           db.StringArray{"/INBOX", "/Work", "/[Gmail]/Starred", "/[Gmail]/Important"},
			MailFolderMapping:       db.StringMap(mapping),
		},
	}
	idx, _ := indexer.NewIndexer(indexer.Config{
		Migrations:    store,
		EncryptionKey: encKey,
		Timeout:       time.Minute,
		SourceFactory: gmailSourceFactoryForServer(srcSrv),
	})
	idx.Start(context.Background(), store.mig.ID)

	proc, _ := NewProcessor(Config{
		Migrations:    store,
		Tasks:         store,
		WorkerID:      "worker-test",
		SecretKey:     encKey,
		MaxThreads:    4,
		ProviderSlots: make(chan struct{}, 4),
	})
	runAllPendingMailTasks(t, proc, store, srcClient, tgtClient)

	if store.mig.FailedFiles != 0 {
		t.Fatalf("FailedFiles = %d, want 0 (disallowed system label should not fail transfer)", store.mig.FailedFiles)
	}
	if got := countIMAPCommands(tgtSrv, "APPEND"); got != 1 {
		t.Fatalf("target APPEND count = %d, want 1", got)
	}
	allMail, _ := tgtSrv.GetMailbox("[Gmail]/All Mail")
	if len(allMail.Messages) != 1 {
		t.Fatalf("target All Mail messages = %d, want 1", len(allMail.Messages))
	}
	labels := allMail.Messages[0].Labels
	for _, want := range []string{`\Inbox`, "Work", `\Starred`} {
		if !slices.Contains(labels, want) {
			t.Errorf("labels = %v, missing %q", labels, want)
		}
	}
	if slices.Contains(labels, `\Important`) {
		t.Errorf("labels = %v, should not contain disallowed \\Important", labels)
	}
}
