package storage

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"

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
