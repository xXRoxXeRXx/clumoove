package storage

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestIsBlockedIPSpecialRanges(t *testing.T) {
	original := blockPrivateEgress.Load()
	t.Cleanup(func() { blockPrivateEgress.Store(original) })
	tests := []struct {
		ip                          string
		blocked, blockedWhenPrivate bool
	}{
		{"0.0.0.0", true, true},
		{"0.1.2.3", true, true},
		{"::", true, true},
		{"::ffff:0.0.0.0", true, true},
		{"::ffff:127.0.0.1", true, true},
		{"224.0.1.1", true, true},
		{"ff0e::1", true, true},
		{"100.100.100.200", true, true},
		{"64:ff9b::7f00:1", true, true},
		{"64:ff9b::a9fe:a9fe", true, true},
		{"100.64.0.1", false, true},
		{"192.168.1.10", false, true},
		{"64:ff9b::c0a8:10a", false, true},
		{"8.8.8.8", false, false},
		{"100.128.0.1", false, false},
		{"2606:4700::1111", false, false},
	}
	for _, tt := range tests {
		for _, private := range []bool{false, true} {
			blockPrivateEgress.Store(private)
			want := tt.blocked
			if private {
				want = tt.blockedWhenPrivate
			}
			if got, _ := isBlockedIP(net.ParseIP(tt.ip)); got != want {
				t.Errorf("isBlockedIP(%s) with blockPrivate=%v = %v, want %v", tt.ip, private, got, want)
			}
		}
	}
}

func TestEgressDialerRejectsBlockedLiteral(t *testing.T) {
	_, err := egressDialer("0.0.0.0")(context.Background(), "tcp", "0.0.0.0:1")
	if err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("dial error = %v, want egress rejection", err)
	}
}

func TestSeafileRejectsPlaintextIssuedLink(t *testing.T) {
	p := &SeafileProvider{BaseURL: "https://8.8.8.8"}
	if _, _, err := p.issuedLinkClient("http://8.8.8.8/seafhttp/files/x"); err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("issuedLinkClient() error = %v, want HTTPS rejection", err)
	}
}

func TestOneDriveDownloadRedirectPolicy(t *testing.T) {
	p := &OneDriveProvider{apiBase: "https://graph.microsoft.com/v1.0"}
	request := func(raw string) *http.Request {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Request{URL: u, Header: http.Header{"Authorization": {"Bearer x"}}}
	}
	if err := p.downloadCheckRedirect(request("http://8.8.8.8/x"), nil); err == nil {
		t.Error("plaintext redirect was accepted")
	}
	if err := p.downloadCheckRedirect(request("https://8.8.8.8/x"), make([]*http.Request, 10)); err == nil {
		t.Error("redirect chain was not capped")
	}
	ok := request("https://8.8.8.8/x")
	if err := p.downloadCheckRedirect(ok, make([]*http.Request, 1)); err != nil || ok.Header.Get("Authorization") != "" {
		t.Errorf("valid redirect: err = %v, authorization = %q", err, ok.Header.Get("Authorization"))
	}
}
