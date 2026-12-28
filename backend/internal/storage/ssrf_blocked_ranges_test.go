package storage

import (
	"context"
	"io"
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

func TestOneDriveUploadSessionRejectsUnsafeURL(t *testing.T) {
	tests := []struct {
		name, uploadURL string
		wantUpload      bool
	}{
		{"plaintext", "http://8.8.8.8/up?sig=secret", false},
		{"loopback", "https://127.0.0.1/up?sig=secret", false},
		{"metadata", "https://169.254.169.254/up?sig=secret", false},
		{"no host", "https:///up?sig=secret", false},
		{"malformed", "https://8.8.8.8/%zz?sig=secret", false},
		{"public https", "https://8.8.8.8/up?sig=secret", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uploaded := false
			client := &http.Client{Transport: uploadSessionTransport(func(req *http.Request) (*http.Response, error) {
				body, status := `{"uploadUrl":"`+tt.uploadURL+`"}`, http.StatusOK
				if req.Method == http.MethodPut {
					uploaded = true
					body, status = `{}`, http.StatusCreated
				}
				return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			p := newOneDriveProvider("token", defaultOneDriveAPIBase, client)
			err := p.sessionUpload(context.Background(), "/file.bin", strings.NewReader("data"), 4, nil)
			if (err == nil) != tt.wantUpload || uploaded != tt.wantUpload {
				t.Fatalf("sessionUpload() error = %v, uploaded = %v, want upload %v", err, uploaded, tt.wantUpload)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatalf("error leaks the upload URL: %v", err)
			}
		})
	}
}

func TestOneDriveUploadChunkRejectsUnsafeRedirect(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: uploadSessionTransport(func(req *http.Request) (*http.Response, error) {
		requests++
		return &http.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Header:     http.Header{"Location": {"https://169.254.169.254/"}},
			Body:       http.NoBody,
			Request:    req,
		}, nil
	})}
	p := newOneDriveProvider("token", defaultOneDriveAPIBase, client)
	err := p.uploadChunk(context.Background(), "https://8.8.8.8/up", []byte("data"), 0, 4)
	if err == nil || !strings.Contains(err.Error(), "redirect host rejected") || requests != 1 {
		t.Fatalf("uploadChunk() error = %v after %d requests, want redirect rejection after 1", err, requests)
	}
}

type uploadSessionTransport func(*http.Request) (*http.Response, error)

func (f uploadSessionTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
