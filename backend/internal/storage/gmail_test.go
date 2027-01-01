package storage

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"backend/internal/imaptest"
)

func newTestGmailProvider(t *testing.T, srv *imaptest.Server, rawURL, username, password string, opts ...ProviderOption) *IMAPProvider {
	t.Helper()
	var po ProviderOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&po)
		}
	}
	p, err := NewGmailProvider(rawURL, username, password, po.OAuthTokenRefresher)
	if err != nil {
		t.Fatalf("NewGmailProvider(%q): %v", rawURL, err)
	}
	p.dialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, srv.Addr())
	}
	p.tlsConfig = &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: "imap.gmail.com",
		RootCAs:    srv.CertPool(),
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestValidateGmailConnectionURL(t *testing.T) {
	t.Parallel()
	valid := []string{
		"oauth://gmail",
		"imaps://imap.gmail.com",
		"imaps://imap.gmail.com:993",
	}
	for _, u := range valid {
		if err := ValidateProviderURL("gmail", u); err != nil {
			t.Errorf("ValidateProviderURL(gmail, %q) = %v, want nil", u, err)
		}
	}

	invalid := []string{
		"",
		"imaps://evil.example.com:993",
		"imap://imap.gmail.com:143?tls=starttls",
		"https://imap.gmail.com",
		"oauth://google",
		"imaps://user:pass@imap.gmail.com:993",
		"imaps://imap.gmail.com:994",
	}
	for _, u := range invalid {
		if err := ValidateProviderURL("gmail", u); err == nil {
			t.Errorf("ValidateProviderURL(gmail, %q) = nil, want error", u)
		}
	}
}

func TestGmailProviderFixedHostViaFactory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		url      string
		wantAuth imapAuthMode
	}{
		{"oauth", "oauth://gmail", imapAuthXOAUTH2},
		{"app password default port", "imaps://imap.gmail.com", imapAuthPassword},
		{"app password fixed url", "imaps://imap.gmail.com:993", imapAuthPassword},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := NewProvider(context.Background(), "gmail", tc.url, "ada@gmail.com", "secret")
			if err != nil {
				t.Fatalf("NewProvider(gmail, %q): %v", tc.url, err)
			}
			p, ok := raw.(*IMAPProvider)
			if !ok {
				t.Fatalf("NewProvider(gmail) returned %T, want *IMAPProvider", raw)
			}
			if p.Host != GmailIMAPHost || p.Port != GmailIMAPPort || p.mode != imapImplicitTLS {
				t.Fatalf("fixed host = %s:%s mode=%v, want %s:%s implicit TLS", p.Host, p.Port, p.mode, GmailIMAPHost, GmailIMAPPort)
			}
			if p.authMode != tc.wantAuth {
				t.Fatalf("authMode = %v, want %v", p.authMode, tc.wantAuth)
			}
		})
	}
}

func TestGmailConnectAppPassword(t *testing.T) {
	t.Parallel()
	srv := imaptest.New(t, imaptest.Options{
		TLSMode:     imaptest.ModeImplicitTLS,
		ServerNames: []string{"imap.gmail.com"},
		Users:       map[string]string{"ada@gmail.com": "abcd efgh ijkl mnop"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/'},
			{Name: "[Gmail]/Sent Mail", Delimiter: '/', Attrs: []string{`\Sent`}},
		},
	})

	p := newTestGmailProvider(t, srv, "imaps://imap.gmail.com:993", "ada@gmail.com", "abcd efgh ijkl mnop")
	ok, err := p.Connect(context.Background())
	if !ok || err != nil {
		t.Fatalf("Connect(app password) = (%v, %v), want (true, nil)", ok, err)
	}
	if srv.ReceivedPlaintextLogin() {
		t.Fatal("server received plaintext login before TLS")
	}

	items, err := p.GetDirectoryListing(context.Background(), "mails", "/")
	if err != nil {
		t.Fatalf("GetDirectoryListing: %v", err)
	}
	if len(items) != 2 || items[0].Name != "INBOX" || items[1].Name != "[Gmail]" {
		t.Fatalf("root listing = %+v, want INBOX and [Gmail]", items)
	}
}

func TestGmailConnectXOAUTH2(t *testing.T) {
	t.Parallel()
	srv := imaptest.New(t, imaptest.Options{
		TLSMode:       imaptest.ModeImplicitTLS,
		ServerNames:   []string{"imap.gmail.com"},
		LoginDisabled: true,
		OAuthTokens:   map[string]string{"ada@gmail.com": "access-token-1"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/'},
		},
	})

	p := newTestGmailProvider(t, srv, "oauth://gmail", "ada@gmail.com", "access-token-1")
	ok, err := p.Connect(context.Background())
	if !ok || err != nil {
		t.Fatalf("Connect(XOAUTH2) = (%v, %v), want (true, nil)", ok, err)
	}
	items, err := p.GetDirectoryListing(context.Background(), "mails", "/")
	if err != nil {
		t.Fatalf("GetDirectoryListing: %v", err)
	}
	if len(items) != 1 || items[0].Name != "INBOX" {
		t.Fatalf("listing = %+v, want [INBOX]", items)
	}

	bad := newTestGmailProvider(t, srv, "oauth://gmail", "ada@gmail.com", "wrong-token")
	ok, err = bad.Connect(context.Background())
	if ok || !errors.Is(err, ErrIMAPAuth) || !errors.Is(err, ErrAuth) {
		t.Fatalf("Connect(bad token) = (%v, %v), want (false, ErrIMAPAuth/ErrAuth)", ok, err)
	}
}

func TestGmailSessionTokenExpiryReconnectsWithRefreshedToken(t *testing.T) {
	t.Parallel()
	var validToken atomic.Value
	validToken.Store("access-token-1")

	srv := imaptest.New(t, imaptest.Options{
		TLSMode:       imaptest.ModeImplicitTLS,
		ServerNames:   []string{"imap.gmail.com"},
		LoginDisabled: true,
		ValidateOAuth: func(user, token string) bool {
			return user == "ada@gmail.com" && token == validToken.Load().(string)
		},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/'},
		},
	})

	var refreshes atomic.Int32
	refresher := func(ctx context.Context) (string, error) {
		refreshes.Add(1)
		validToken.Store("access-token-2")
		return "access-token-2", nil
	}

	p := newTestGmailProvider(t, srv, "oauth://gmail", "ada@gmail.com", "access-token-1", WithProviderOAuthTokenRefresher(refresher))
	if ok, err := p.Connect(context.Background()); !ok || err != nil {
		t.Fatalf("initial Connect = (%v, %v), want (true, nil)", ok, err)
	}

	// Expire the active session's token while connected.
	srv.ExpireToken("access-token-1")

	// The next operation must transparently refresh the token, reconnect, and succeed.
	items, err := p.GetDirectoryListing(context.Background(), "mails", "/")
	if err != nil {
		t.Fatalf("GetDirectoryListing after token expiry = %v, want nil (transparent reconnect)", err)
	}
	if len(items) != 1 || items[0].Name != "INBOX" {
		t.Fatalf("listing after reconnect = %+v, want [INBOX]", items)
	}
	if got := refreshes.Load(); got != 1 {
		t.Fatalf("refresher calls = %d, want 1", got)
	}
}

func TestGmailSessionRevokedRefreshTokenFailsWithAuthError(t *testing.T) {
	t.Parallel()
	srv := imaptest.New(t, imaptest.Options{
		TLSMode:       imaptest.ModeImplicitTLS,
		ServerNames:   []string{"imap.gmail.com"},
		LoginDisabled: true,
		OAuthTokens:   map[string]string{"ada@gmail.com": "access-token-1"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/'},
		},
	})

	revokedErr := errors.New("refresh token revoked")
	refresher := func(ctx context.Context) (string, error) {
		return "", revokedErr
	}

	p := newTestGmailProvider(t, srv, "oauth://gmail", "ada@gmail.com", "access-token-1", WithProviderOAuthTokenRefresher(refresher))
	if ok, err := p.Connect(context.Background()); !ok || err != nil {
		t.Fatalf("initial Connect = (%v, %v), want (true, nil)", ok, err)
	}

	srv.ExpireToken("access-token-1")

	_, err := p.GetDirectoryListing(context.Background(), "mails", "/")
	if !errors.Is(err, revokedErr) || !errors.Is(err, ErrAuth) {
		t.Fatalf("GetDirectoryListing with revoked refresh token = %v, want error wrapping revokedErr and ErrAuth", err)
	}
}
