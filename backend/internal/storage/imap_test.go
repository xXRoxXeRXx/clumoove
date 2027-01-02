package storage

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"backend/internal/imaptest"
)

func TestValidateIMAPConnectionURL(t *testing.T) {
	tests := []struct {
		name    string
		url     string
		wantErr bool
	}{
		{name: "implicit default port", url: "imaps://mail.example.test"},
		{name: "implicit custom port", url: "imaps://mail.example.test:1993"},
		{name: "starttls default port", url: "imap://mail.example.test?tls=starttls"},
		{name: "starttls custom port", url: "imap://mail.example.test:1143?tls=starttls"},
		{name: "plaintext rejected", url: "imap://mail.example.test", wantErr: true},
		{name: "wrong tls param", url: "imap://mail.example.test?tls=none", wantErr: true},
		{name: "implicit with query param rejected", url: "imaps://mail.example.test?tls=starttls", wantErr: true},
		{name: "extra query param rejected", url: "imap://mail.example.test?tls=starttls&foo=bar", wantErr: true},
		{name: "userinfo rejected", url: "imaps://alice:secret@mail.example.test", wantErr: true},
		{name: "path rejected", url: "imaps://mail.example.test/INBOX", wantErr: true},
		{name: "fragment rejected", url: "imaps://mail.example.test#frag", wantErr: true},
		{name: "https rejected", url: "https://mail.example.test", wantErr: true},
		{name: "bad port rejected", url: "imaps://mail.example.test:70000", wantErr: true},
		{name: "empty host rejected", url: "imaps://", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateIMAPConnectionURL(tt.url)
			if tt.wantErr && err == nil {
				t.Fatalf("ValidateIMAPConnectionURL(%q) = nil, want error", tt.url)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("ValidateIMAPConnectionURL(%q) error = %v, want nil", tt.url, err)
			}
		})
	}
}

func newTestIMAPProvider(t *testing.T, rawURL, username, password string, srv *imaptest.Server) *IMAPProvider {
	t.Helper()
	host, port, mode, err := parseIMAPURL(rawURL)
	if err != nil {
		t.Fatalf("parseIMAPURL(%q): %v", rawURL, err)
	}
	p := &IMAPProvider{
		Host:     host,
		Port:     port,
		Username: username,
		Password: password,
		mode:     mode,
		tlsConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: host,
			RootCAs:    srv.CertPool(),
		},
		dialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Addr())
		},
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestIMAPConnectImplicitTLSAndStartTLS(t *testing.T) {
	modes := []struct {
		name    string
		tlsMode imaptest.TLSMode
		urlFmt  func(port string) string
	}{
		{
			name:    "implicit TLS",
			tlsMode: imaptest.ModeImplicitTLS,
			urlFmt:  func(port string) string { return "imaps://mail.example.test:" + port },
		},
		{
			name:    "enforced STARTTLS",
			tlsMode: imaptest.ModeStartTLS,
			urlFmt:  func(port string) string { return "imap://mail.example.test:" + port + "?tls=starttls" },
		},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			srv := imaptest.New(t, imaptest.Options{
				TLSMode:     tc.tlsMode,
				ServerNames: []string{"mail.example.test"},
				Users:       map[string]string{"alice@example.test": "app-secret-123"},
			})

			p := newTestIMAPProvider(t, tc.urlFmt(srv.Port()), "alice@example.test", "app-secret-123", srv)
			ok, err := p.Connect(context.Background())
			if err != nil || !ok {
				t.Fatalf("Connect() = (%v, %v), want (true, nil)", ok, err)
			}
			if srv.ReceivedPlaintextLogin() {
				t.Fatal("server received credentials before TLS was established")
			}
		})
	}
}

func TestIMAPConnectErrorClassification(t *testing.T) {
	t.Run("wrong credentials returns ErrIMAPAuth and hides email", func(t *testing.T) {
		srv := imaptest.New(t, imaptest.Options{
			TLSMode:     imaptest.ModeImplicitTLS,
			ServerNames: []string{"mail.example.test"},
			Users:       map[string]string{"alice@example.test": "correct-pass"},
		})
		p := newTestIMAPProvider(t, "imaps://mail.example.test:"+srv.Port(), "alice@example.test", "wrong-pass", srv)
		ok, err := p.Connect(context.Background())
		if ok || !errors.Is(err, ErrIMAPAuth) || !errors.Is(err, ErrAuth) {
			t.Fatalf("Connect() = (%v, %v), want (false, ErrIMAPAuth/ErrAuth)", ok, err)
		}
		if strings.Contains(err.Error(), "alice@example.test") || strings.Contains(err.Error(), "wrong-pass") {
			t.Fatalf("error leaked sensitive data: %q", err.Error())
		}
	})

	t.Run("disabled IMAP returns ErrIMAPDisabled", func(t *testing.T) {
		srv := imaptest.New(t, imaptest.Options{
			TLSMode:      imaptest.ModeImplicitTLS,
			ServerNames:  []string{"mail.example.test"},
			Users:        map[string]string{"alice@example.test": "correct-pass"},
			IMAPDisabled: true,
		})
		p := newTestIMAPProvider(t, "imaps://mail.example.test:"+srv.Port(), "alice@example.test", "correct-pass", srv)
		ok, err := p.Connect(context.Background())
		if ok || !errors.Is(err, ErrIMAPDisabled) {
			t.Fatalf("Connect() = (%v, %v), want (false, ErrIMAPDisabled)", ok, err)
		}
	})

	t.Run("invalid certificate returns ErrTLSCertificate without sending credentials", func(t *testing.T) {
		srv := imaptest.New(t, imaptest.Options{
			TLSMode:     imaptest.ModeStartTLS,
			ServerNames: []string{"mail.example.test"},
			InvalidCert: true,
			Users:       map[string]string{"alice@example.test": "secret"},
		})
		p := newTestIMAPProvider(t, "imap://mail.example.test:"+srv.Port()+"?tls=starttls", "alice@example.test", "secret", srv)
		ok, err := p.Connect(context.Background())
		if ok || !errors.Is(err, ErrTLSCertificate) {
			t.Fatalf("Connect() = (%v, %v), want (false, ErrTLSCertificate)", ok, err)
		}
		if srv.ReceivedPlaintextLogin() {
			t.Fatal("credentials were sent despite invalid certificate")
		}
	})

	t.Run("server without STARTTLS is refused without sending credentials", func(t *testing.T) {
		srv := imaptest.New(t, imaptest.Options{
			TLSMode:     imaptest.ModePlainOnly,
			ServerNames: []string{"mail.example.test"},
			Users:       map[string]string{"alice@example.test": "secret"},
		})
		p := newTestIMAPProvider(t, "imap://mail.example.test:"+srv.Port()+"?tls=starttls", "alice@example.test", "secret", srv)
		ok, err := p.Connect(context.Background())
		if ok || !errors.Is(err, ErrTLSCertificate) {
			t.Fatalf("Connect() = (%v, %v), want (false, ErrTLSCertificate)", ok, err)
		}
		if srv.ReceivedPlaintextLogin() {
			t.Fatal("credentials were sent over plaintext when STARTTLS was unavailable")
		}
	})

	t.Run("unreachable server returns ErrServerUnreachable", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		deadAddr := ln.Addr().String()
		_, port, _ := net.SplitHostPort(deadAddr)
		_ = ln.Close()

		p := &IMAPProvider{
			Host:      "mail.example.test",
			Port:      port,
			Username:  "alice@example.test",
			Password:  "secret",
			mode:      imapImplicitTLS,
			tlsConfig: &tls.Config{MinVersion: tls.VersionTLS12, ServerName: "mail.example.test"},
			dialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, deadAddr)
			},
		}
		ok, err := p.Connect(context.Background())
		if ok || !errors.Is(err, ErrServerUnreachable) {
			t.Fatalf("Connect() = (%v, %v), want (false, ErrServerUnreachable)", ok, err)
		}
	})
}

func TestIMAPSSRFValidation(t *testing.T) {
	for _, blocked := range []string{
		"imaps://127.0.0.1:993",
		"imaps://169.254.169.254:993",
		"imap://localhost:143?tls=starttls",
	} {
		if _, err := NewProvider(context.Background(), "imap", blocked, "u", "p"); err == nil {
			t.Fatalf("NewProvider(%q) succeeded, want SSRF error", blocked)
		}
	}
}

func TestIMAPFolderListingNestingAndNonASCII(t *testing.T) {
	srv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"mail.example.test"},
		Users:       map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/'},
			{Name: "Entwürfe", Delimiter: '/', Attrs: []string{`\Drafts`}},
			{Name: "日本語", Delimiter: '/'},
			{Name: "Müller & Söhne/Rechnungen/2026", Delimiter: '/'},
			{Name: "Work", Delimiter: '/', Attrs: []string{`\HasChildren`}},
			{Name: "Work/Projects", Delimiter: '/'},
		},
	})

	p := newTestIMAPProvider(t, "imaps://mail.example.test:"+srv.Port(), "alice@example.test", "secret", srv)
	if ok, err := p.Connect(context.Background()); err != nil || !ok {
		t.Fatalf("Connect() = (%v, %v)", ok, err)
	}

	// Non-mails resource types must be rejected.
	for _, rt := range []string{"files", "calendars", "contacts"} {
		if _, err := p.GetDirectoryListing(context.Background(), rt, "/"); !errors.Is(err, ErrUnsupportedResourceType) {
			t.Fatalf("GetDirectoryListing(%q) err = %v, want ErrUnsupportedResourceType", rt, err)
		}
	}

	// Root listing: top-level folders including non-ASCII and synthesized parent "Müller & Söhne".
	rootItems, err := p.GetDirectoryListing(context.Background(), "mails", "/")
	if err != nil {
		t.Fatalf("GetDirectoryListing(/) error = %v", err)
	}
	var rootNames []string
	for _, item := range rootItems {
		if !item.IsDir {
			t.Fatalf("expected folder item, got non-dir %+v", item)
		}
		rootNames = append(rootNames, item.Name)
	}
	for _, want := range []string{"INBOX", "Entwürfe", "日本語", "Müller & Söhne", "Work"} {
		if !slices.Contains(rootNames, want) {
			t.Fatalf("root listing %v missing %q", rootNames, want)
		}
	}

	// Nested listing under "/Work"
	workItems, err := p.GetDirectoryListing(context.Background(), "mails", "/Work")
	if err != nil {
		t.Fatalf("GetDirectoryListing(/Work) error = %v", err)
	}
	if len(workItems) != 1 || workItems[0].Name != "Projects" || workItems[0].Path != "/Work/Projects" {
		t.Fatalf("GetDirectoryListing(/Work) = %+v, want [Projects]", workItems)
	}

	// Nested non-ASCII listing under "/Müller & Söhne/Rechnungen"
	nestedItems, err := p.GetDirectoryListing(context.Background(), "mails", "/Müller & Söhne/Rechnungen")
	if err != nil {
		t.Fatalf("GetDirectoryListing(/Müller & Söhne/Rechnungen) error = %v", err)
	}
	if len(nestedItems) != 1 || nestedItems[0].Name != "2026" || nestedItems[0].Path != "/Müller & Söhne/Rechnungen/2026" {
		t.Fatalf("nested listing = %+v, want [2026]", nestedItems)
	}
}

func TestIMAPFolderListingDotDelimiter(t *testing.T) {
	srv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"mail.example.test"},
		Users:       map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '.'},
			{Name: "INBOX.Gesendet", Delimiter: '.', Attrs: []string{`\Sent`}},
			{Name: "INBOX.Archiv.2026", Delimiter: '.'},
		},
	})

	p := newTestIMAPProvider(t, "imaps://mail.example.test:"+srv.Port(), "alice@example.test", "secret", srv)
	if ok, err := p.Connect(context.Background()); err != nil || !ok {
		t.Fatalf("Connect() = (%v, %v)", ok, err)
	}

	inboxChildren, err := p.GetDirectoryListing(context.Background(), "mails", "/INBOX")
	if err != nil {
		t.Fatalf("GetDirectoryListing(/INBOX) error = %v", err)
	}
	var names []string
	for _, item := range inboxChildren {
		names = append(names, item.Name)
	}
	if !slices.Contains(names, "Gesendet") || !slices.Contains(names, "Archiv") {
		t.Fatalf("INBOX children = %v, want Gesendet and Archiv", names)
	}
}

func TestIMAPReadOnlyListAndStreamMessage(t *testing.T) {
	receivedAt := time.Date(2026, 3, 15, 10, 30, 0, 0, time.UTC)
	rawMsg := []byte("Message-ID: <msg-1@example.test>\r\n" +
		"Date: Sun, 15 Mar 2026 10:29:00 +0000\r\n" +
		"From: Alice <alice@example.test>\r\n" +
		"To: Bob <bob@example.test>\r\n" +
		"Subject: Signed report with attachment\r\n" +
		"Content-Type: multipart/signed; boundary=abc\r\n\r\n" +
		"--abc\r\nHello Bob!\r\n--abc--\r\n")

	srv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"mail.example.test"},
		Users:       map[string]string{"alice@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{
				Name:        "INBOX",
				Delimiter:   '/',
				UIDValidity: 42,
				Messages: []imaptest.Message{
					{
						UID:          7,
						Flags:        []string{`\Answered`, `\Flagged`, `$Important`},
						InternalDate: receivedAt,
						Body:         rawMsg,
					},
				},
			},
		},
	})

	p := newTestIMAPProvider(t, "imaps://mail.example.test:"+srv.Port(), "alice@example.test", "secret", srv)
	ctx := context.Background()
	if ok, err := p.Connect(ctx); err != nil || !ok {
		t.Fatalf("Connect() = (%v, %v)", ok, err)
	}

	msgs, err := p.ListMailMessages(ctx, "/INBOX")
	if err != nil {
		t.Fatalf("ListMailMessages(/INBOX) error = %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("len(msgs) = %d, want 1", len(msgs))
	}
	m := msgs[0]
	if m.UIDValidity != 42 || m.UID != 7 || m.Size != int64(len(rawMsg)) {
		t.Fatalf("unexpected identity/size: %+v", m)
	}
	if !m.InternalDate.Equal(receivedAt) {
		t.Fatalf("InternalDate = %v, want %v", m.InternalDate, receivedAt)
	}
	if !slices.Contains(m.Flags, `\Answered`) || !slices.Contains(m.Flags, `\Flagged`) {
		t.Fatalf("Flags = %v, want \\Answered and \\Flagged", m.Flags)
	}
	if !slices.Contains(m.Keywords, `$Important`) {
		t.Fatalf("Keywords = %v, want $Important", m.Keywords)
	}
	if m.MessageID != "<msg-1@example.test>" || m.Subject != "Signed report with attachment" {
		t.Fatalf("headers = %+v", m)
	}

	rc, err := p.StreamMailMessage(ctx, m.Mailbox, m.UIDValidity, m.UID)
	if err != nil {
		t.Fatalf("StreamMailMessage error = %v", err)
	}
	gotBody, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll error = %v", err)
	}
	if !bytes.Equal(gotBody, rawMsg) {
		t.Fatalf("streamed body differs from original")
	}

	// Source must NEVER receive a mutating command (no SELECT, no non-PEEK FETCH, etc.)
	if srv.HasMutatingCommands() {
		t.Fatalf("source received mutating commands: %v", srv.MutatingCommands())
	}
	mb, _ := srv.GetMailbox("INBOX")
	if slices.Contains(mb.Messages[0].Flags, `\Seen`) {
		t.Fatalf("source message was marked \\Seen after read")
	}
}

func TestIMAPCreateDirectoryAndAppendWithKeywordsAndDuplicateLookup(t *testing.T) {
	receivedAt := time.Date(2026, 4, 1, 8, 15, 0, 0, time.UTC)
	rawMsg := []byte("Message-ID: <abc-99@example.test>\r\n" +
		"Date: Wed, 01 Apr 2026 08:14:00 +0000\r\n" +
		"From: Alice <alice@example.test>\r\n" +
		"Subject: Project Update\r\n\r\n" +
		"Body content here.\r\n")

	tgtSrv := imaptest.New(t, imaptest.Options{
		TLSMode:          imaptest.ModeImplicitTLS,
		ServerNames:      []string{"target.example.test"},
		Users:            map[string]string{"bob@example.test": "secret"},
		DefaultDelimiter: '.',
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '.'},
		},
	})

	tgt := newTestIMAPProvider(t, "imaps://target.example.test:"+tgtSrv.Port(), "bob@example.test", "secret", tgtSrv)
	ctx := context.Background()
	if ok, err := tgt.Connect(ctx); err != nil || !ok {
		t.Fatalf("Connect() = (%v, %v)", ok, err)
	}

	// Creating nested folder converts "/" to target's "." delimiter.
	if err := tgt.CreateDirectory(ctx, "mails", "/Work/Projects"); err != nil {
		t.Fatalf("CreateDirectory(/Work/Projects) error = %v", err)
	}
	if _, ok := tgtSrv.GetMailbox("Work.Projects"); !ok {
		t.Fatalf("expected Work.Projects to be created on target")
	}
	// Idempotent re-create succeeds.
	if err := tgt.CreateDirectory(ctx, "mails", "/Work/Projects"); err != nil {
		t.Fatalf("idempotent CreateDirectory error = %v", err)
	}

	res, err := tgt.AppendMailMessage(ctx, "/Work/Projects", bytes.NewReader(rawMsg), int64(len(rawMsg)), MailAppendOptions{
		InternalDate: receivedAt,
		Flags:        []string{`\Seen`, `\Flagged`, `\Draft`},
		Keywords:     []string{`$Important`, `CustomTag`},
	})
	if err != nil {
		t.Fatalf("AppendMailMessage error = %v", err)
	}
	if res.TargetResourceID == "" || res.StoredSize != int64(len(rawMsg)) || len(res.DroppedKeywords) != 0 {
		t.Fatalf("unexpected AppendMailMessage result: %+v", res)
	}

	mb, ok := tgtSrv.GetMailbox("Work.Projects")
	if !ok || len(mb.Messages) != 1 {
		t.Fatalf("target mailbox state = (%+v, %v)", mb, ok)
	}
	stored := mb.Messages[0]
	if !bytes.Equal(stored.Body, rawMsg) {
		t.Fatalf("stored body mismatch")
	}
	if !stored.InternalDate.Equal(receivedAt) {
		t.Fatalf("stored InternalDate = %v, want %v", stored.InternalDate, receivedAt)
	}
	for _, wantFlag := range []string{`\Seen`, `\Flagged`, `\Draft`, `$Important`, `CustomTag`} {
		if !slices.Contains(stored.Flags, wantFlag) {
			t.Fatalf("stored flags %v missing %q", stored.Flags, wantFlag)
		}
	}

	// Duplicate lookup: Message-ID + Date + From + Subject together must match.
	dup, err := tgt.FindMailDuplicate(ctx, "/Work/Projects", MailDuplicateQuery{
		MessageID: "<abc-99@example.test>",
		Date:      "Wed, 01 Apr 2026 08:14:00 +0000",
		From:      "Alice <alice@example.test>",
		Subject:   "Project Update",
		Size:      int64(len(rawMsg)),
	})
	if err != nil || !dup {
		t.Fatalf("FindMailDuplicate(exact) = (%v, %v), want (true, nil)", dup, err)
	}
	// Message-ID alone is NOT sufficient if Subject differs.
	dupDiffSubj, err := tgt.FindMailDuplicate(ctx, "/Work/Projects", MailDuplicateQuery{
		MessageID: "<abc-99@example.test>",
		Date:      "Wed, 01 Apr 2026 08:14:00 +0000",
		From:      "Alice <alice@example.test>",
		Subject:   "Different Subject",
		Size:      int64(len(rawMsg)),
	})
	if err != nil || dupDiffSubj {
		t.Fatalf("FindMailDuplicate(diff subject) = (%v, %v), want (false, nil)", dupDiffSubj, err)
	}
}

func TestIMAPAppendErrorsAndKeywordFallback(t *testing.T) {
	ctx := context.Background()
	rawMsg := []byte("Date: Wed, 01 Apr 2026 08:14:00 +0000\r\nFrom: a@b.test\r\nSubject: NoMsgID\r\n\r\nHello\r\n")

	t.Run("no keywords supported drops keywords and reports them", func(t *testing.T) {
		srv := imaptest.New(t, imaptest.Options{
			TLSMode:     imaptest.ModeImplicitTLS,
			ServerNames: []string{"target.example.test"},
			Users:       map[string]string{"bob@example.test": "secret"},
			NoKeywords:  true,
			Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/'}},
		})
		p := newTestIMAPProvider(t, "imaps://target.example.test:"+srv.Port(), "bob@example.test", "secret", srv)
		if _, err := p.Connect(ctx); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		res, err := p.AppendMailMessage(ctx, "/INBOX", bytes.NewReader(rawMsg), int64(len(rawMsg)), MailAppendOptions{
			Flags:    []string{`\Seen`},
			Keywords: []string{`$Custom1`, `Tag2`},
		})
		if err != nil {
			t.Fatalf("AppendMailMessage: %v", err)
		}
		if len(res.DroppedKeywords) != 2 {
			t.Fatalf("DroppedKeywords = %v, want 2 dropped keywords", res.DroppedKeywords)
		}
		// Without Message-ID, duplicate check compares Date + From + Subject + Size.
		dup, err := p.FindMailDuplicate(ctx, "/INBOX", MailDuplicateQuery{
			Date:    "Wed, 01 Apr 2026 08:14:00 +0000",
			From:    "a@b.test",
			Subject: "NoMsgID",
			Size:    int64(len(rawMsg)),
		})
		if err != nil || !dup {
			t.Fatalf("FindMailDuplicate(no msg-id, same size) = (%v, %v), want (true, nil)", dup, err)
		}
		dupWrongSize, err := p.FindMailDuplicate(ctx, "/INBOX", MailDuplicateQuery{
			Date:    "Wed, 01 Apr 2026 08:14:00 +0000",
			From:    "a@b.test",
			Subject: "NoMsgID",
			Size:    int64(len(rawMsg)) + 10,
		})
		if err != nil || dupWrongSize {
			t.Fatalf("FindMailDuplicate(no msg-id, wrong size) = (%v, %v), want (false, nil)", dupWrongSize, err)
		}
	})

	t.Run("mailbox full returns ErrIMAPMailboxFull", func(t *testing.T) {
		srv := imaptest.New(t, imaptest.Options{
			TLSMode:     imaptest.ModeImplicitTLS,
			ServerNames: []string{"target.example.test"},
			Users:       map[string]string{"bob@example.test": "secret"},
			MailboxFull: true,
			Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/'}},
		})
		p := newTestIMAPProvider(t, "imaps://target.example.test:"+srv.Port(), "bob@example.test", "secret", srv)
		_, _ = p.Connect(ctx)
		_, err := p.AppendMailMessage(ctx, "/INBOX", bytes.NewReader(rawMsg), int64(len(rawMsg)), MailAppendOptions{})
		if !errors.Is(err, ErrIMAPMailboxFull) {
			t.Fatalf("err = %v, want ErrIMAPMailboxFull", err)
		}
	})

	t.Run("rejected message returns ErrIMAPMessageRejected wrapping ErrPermanentTransfer", func(t *testing.T) {
		srv := imaptest.New(t, imaptest.Options{
			TLSMode:     imaptest.ModeImplicitTLS,
			ServerNames: []string{"target.example.test"},
			Users:       map[string]string{"bob@example.test": "secret"},
			Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/'}},
			RejectMessageFunc: func(_ string, _ []byte) (bool, string) {
				return true, "Message exceeds maximum size"
			},
		})
		p := newTestIMAPProvider(t, "imaps://target.example.test:"+srv.Port(), "bob@example.test", "secret", srv)
		_, _ = p.Connect(ctx)
		_, err := p.AppendMailMessage(ctx, "/INBOX", bytes.NewReader(rawMsg), int64(len(rawMsg)), MailAppendOptions{})
		if !errors.Is(err, ErrIMAPMessageRejected) || !errors.Is(err, ErrPermanentTransfer) {
			t.Fatalf("err = %v, want ErrIMAPMessageRejected/ErrPermanentTransfer", err)
		}
	})

	t.Run("temporary rate limit on append returns ErrIMAPRateLimit and RetryAfterError", func(t *testing.T) {
		srv := imaptest.New(t, imaptest.Options{
			TLSMode:     imaptest.ModeImplicitTLS,
			ServerNames: []string{"target.example.test"},
			Users:       map[string]string{"bob@example.test": "secret"},
			RateLimited: true,
			Mailboxes:   []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/'}},
		})
		p := newTestIMAPProvider(t, "imaps://target.example.test:"+srv.Port(), "bob@example.test", "secret", srv)
		_, _ = p.Connect(ctx)
		_, err := p.AppendMailMessage(ctx, "/INBOX", bytes.NewReader(rawMsg), int64(len(rawMsg)), MailAppendOptions{})
		if !errors.Is(err, ErrIMAPRateLimit) {
			t.Fatalf("err = %v, want ErrIMAPRateLimit", err)
		}
		if errors.Is(err, ErrIMAPMailboxFull) || errors.Is(err, ErrIMAPAuth) || errors.Is(err, ErrIMAPMessageRejected) {
			t.Fatalf("rate limit error %v must not match mailbox-full, auth, or permanent rejection", err)
		}
		var retryAfter *RetryAfterError
		if !errors.As(err, &retryAfter) || retryAfter.After <= 0 {
			t.Fatalf("err = %v, want positive RetryAfterError", err)
		}
	})

	t.Run("temporary rate limit on fetch returns ErrIMAPRateLimit", func(t *testing.T) {
		srv := imaptest.New(t, imaptest.Options{
			TLSMode:     imaptest.ModeImplicitTLS,
			ServerNames: []string{"source.example.test"},
			Users:       map[string]string{"alice@example.test": "secret"},
			RateLimited: true,
			Mailboxes: []imaptest.Mailbox{{
				Name:      "INBOX",
				Delimiter: '/',
				Messages:  []imaptest.Message{{UID: 1, Body: rawMsg}},
			}},
		})
		p := newTestIMAPProvider(t, "imaps://source.example.test:"+srv.Port(), "alice@example.test", "secret", srv)
		_, _ = p.Connect(ctx)
		if _, err := p.ListMailMessages(ctx, "/INBOX"); !errors.Is(err, ErrIMAPRateLimit) {
			t.Fatalf("ListMailMessages err = %v, want ErrIMAPRateLimit", err)
		}
		rc, err := p.StreamMailMessage(ctx, "INBOX", 1, 1)
		if err == nil {
			_, err = io.ReadAll(rc)
			_ = rc.Close()
		}
		if !errors.Is(err, ErrIMAPRateLimit) {
			t.Fatalf("StreamMailMessage err = %v, want ErrIMAPRateLimit", err)
		}
	})
}

func newTestOutlookProvider(t *testing.T, username, token string, srv *imaptest.Server, refresher func(context.Context, bool) (string, error)) *IMAPProvider {
	t.Helper()
	p, err := NewOutlookIMAPProvider(username, token, refresher)
	if err != nil {
		t.Fatalf("NewOutlookIMAPProvider: %v", err)
	}
	p.tlsConfig = &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: OutlookIMAPHost,
		RootCAs:    srv.CertPool(),
	}
	p.dialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, srv.Addr())
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestOutlookIMAPFixedHostXOAUTH2AndListing(t *testing.T) {
	srv := imaptest.New(t, imaptest.Options{
		TLSMode:       imaptest.ModeImplicitTLS,
		ServerNames:   []string{OutlookIMAPHost},
		LoginDisabled: true,
		OAuthTokens:   map[string]string{"alice@contoso.test": "ms-access-token-1"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/'},
			{Name: "Sent Items", Delimiter: '/', Attrs: []string{`\Sent`}},
		},
	})

	p := newTestOutlookProvider(t, "alice@contoso.test", "ms-access-token-1", srv, nil)
	if p.Host != OutlookIMAPHost || p.Port != OutlookIMAPPort {
		t.Fatalf("Outlook host:port = %s:%s, want %s:%s", p.Host, p.Port, OutlookIMAPHost, OutlookIMAPPort)
	}

	ok, err := p.Connect(context.Background())
	if err != nil || !ok {
		t.Fatalf("Connect() = (%v, %v), want (true, nil)", ok, err)
	}
	if srv.ReceivedPlaintextLogin() {
		t.Fatal("XOAUTH2 credentials sent before TLS")
	}

	items, err := p.GetDirectoryListing(context.Background(), "mails", "/")
	if err != nil {
		t.Fatalf("GetDirectoryListing(/) error = %v", err)
	}
	if len(items) != 2 || items[0].Name != "INBOX" || items[1].Name != "Sent Items" {
		t.Fatalf("items = %+v, want [INBOX, Sent Items]", items)
	}

	// Non-mails resource types must still be rejected.
	if _, err := p.GetDirectoryListing(context.Background(), "files", "/"); !errors.Is(err, ErrUnsupportedResourceType) {
		t.Fatalf("GetDirectoryListing(files) err = %v, want ErrUnsupportedResourceType", err)
	}
}

func TestOutlookIMAPDisabledErrorClassification(t *testing.T) {
	srv := imaptest.New(t, imaptest.Options{
		TLSMode:             imaptest.ModeImplicitTLS,
		ServerNames:         []string{OutlookIMAPHost},
		LoginDisabled:       true,
		OAuthTokens:         map[string]string{"alice@contoso.test": "ms-access-token-1"},
		IMAPDisabled:        true,
		IMAPDisabledMessage: "User is authenticated but not connected.",
	})

	p := newTestOutlookProvider(t, "alice@contoso.test", "ms-access-token-1", srv, nil)
	ok, err := p.Connect(context.Background())
	if ok || !errors.Is(err, ErrIMAPDisabled) {
		t.Fatalf("Connect() = (%v, %v), want (false, ErrIMAPDisabled)", ok, err)
	}
}

func TestOutlookIMAPSessionSurvivesTokenExpiry(t *testing.T) {
	srv := imaptest.New(t, imaptest.Options{
		TLSMode:       imaptest.ModeImplicitTLS,
		ServerNames:   []string{OutlookIMAPHost},
		LoginDisabled: true,
		OAuthTokens:   map[string]string{"alice@contoso.test": "ms-token-v1"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/'},
			{Name: "Archive", Delimiter: '/'},
		},
	})

	refreshCalls := 0
	refresher := func(_ context.Context, force bool) (string, error) {
		refreshCalls++
		if force {
			return "ms-token-v2", nil
		}
		return "ms-token-v1", nil
	}

	p := newTestOutlookProvider(t, "alice@contoso.test", "ms-token-v1", srv, refresher)
	if ok, err := p.Connect(context.Background()); err != nil || !ok {
		t.Fatalf("initial Connect() = (%v, %v)", ok, err)
	}

	// Simulate token expiry mid-session: server requires v2 token and drops the
	// existing connection with BYE on the next command.
	srv.SetOAuthToken("alice@contoso.test", "ms-token-v2")
	srv.SetDropNextCommand(true)

	items, err := p.GetDirectoryListing(context.Background(), "mails", "/")
	if err != nil {
		t.Fatalf("GetDirectoryListing after token expiry failed: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("items after reconnect = %+v, want 2 folders", items)
	}
	if refreshCalls == 0 {
		t.Fatal("expected token refresher to be called on expired session")
	}
}

func TestOutlookFactoryIgnoresURLAndRequiresCredentials(t *testing.T) {
	p, err := NewProvider(context.Background(), "outlook", "oauth://outlook", "alice@contoso.test", "access-token")
	if err != nil {
		t.Fatalf("NewProvider(outlook) error = %v", err)
	}
	defer p.Close()
	imapProv, ok := p.(*IMAPProvider)
	if !ok {
		t.Fatalf("NewProvider(outlook) type = %T, want *IMAPProvider", p)
	}
	if imapProv.Host != OutlookIMAPHost || imapProv.Port != OutlookIMAPPort {
		t.Fatalf("host:port = %s:%s, want %s:%s", imapProv.Host, imapProv.Port, OutlookIMAPHost, OutlookIMAPPort)
	}
	if _, err := NewProvider(context.Background(), "outlook", "", "", ""); err == nil {
		t.Fatal("NewProvider(outlook) without credentials succeeded, want error")
	}
	if _, err := NewProvider(context.Background(), "outlook", "", "alice@contoso.test", ""); err == nil {
		t.Fatal("NewProvider(outlook) without token succeeded, want error")
	}
}
