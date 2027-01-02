package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"backend/internal/imaptest"
)

// within fails the test if call does not return in time.
func within(t *testing.T, limit time.Duration, call func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("no answer within %v", limit)
		return nil
	}
}

func TestIMAPCancelEndsAWaitForASilentServer(t *testing.T) {
	calls := map[string]func(context.Context, *IMAPProvider) error{
		"LIST": func(ctx context.Context, p *IMAPProvider) error {
			_, err := p.ListMailFolders(ctx)
			return err
		},
		"EXAMINE": func(ctx context.Context, p *IMAPProvider) error {
			_, err := p.ListMailMessages(ctx, "/INBOX")
			return err
		},
		"APPEND": func(ctx context.Context, p *IMAPProvider) error {
			body := robustnessMail("<1@x>", "a")
			_, err := p.AppendMailMessage(ctx, "/INBOX", bytes.NewReader(body), int64(len(body)), MailAppendOptions{})
			return err
		},
	}
	for command, call := range calls {
		t.Run(command, func(t *testing.T) {
			p, _ := newRobustnessProvider(t, imaptest.Options{HangOn: command, Mailboxes: []imaptest.Mailbox{{Name: "INBOX"}}})
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			if err := within(t, 15*time.Second, func() error { return call(ctx, p) }); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want context.DeadlineExceeded", err)
			}
		})
	}
}

func TestIMAPSilentServerRunsIntoTheResponseTimeout(t *testing.T) {
	previous := imapResponseTimeout
	imapResponseTimeout = 300 * time.Millisecond
	t.Cleanup(func() { imapResponseTimeout = previous })
	p, _ := newRobustnessProvider(t, imaptest.Options{HangOn: "LIST", Mailboxes: []imaptest.Mailbox{{Name: "INBOX"}}})
	err := within(t, 15*time.Second, func() error {
		_, err := p.ListMailFolders(context.Background())
		return err
	})
	if !errors.Is(err, ErrServerUnreachable) {
		t.Fatalf("err = %v, want ErrServerUnreachable", err)
	}
}

// The timeout is about a server that does not answer, not about an idle session.
func TestIMAPSessionMayIdleBetweenOperations(t *testing.T) {
	previous := imapResponseTimeout
	imapResponseTimeout = time.Second
	t.Cleanup(func() { imapResponseTimeout = previous })
	p, srv := newRobustnessProvider(t, imaptest.Options{Mailboxes: []imaptest.Mailbox{{Name: "INBOX"}}})
	if _, err := p.ListMailFolders(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := p.ListMailFolders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := countCommands(srv, "LOGIN") + countCommands(srv, "AUTHENTICATE"); n != 1 {
		t.Fatalf("signed in %d times, want once", n)
	}
}

func countCommands(srv *imaptest.Server, name string) (n int) {
	for _, c := range srv.Commands() {
		if c.Name == name {
			n++
		}
	}
	return n
}

func TestIMAPReconnectsAfterADroppedSession(t *testing.T) {
	p, srv := newRobustnessProvider(t, imaptest.Options{Mailboxes: []imaptest.Mailbox{{Name: "INBOX"}}})
	if _, err := p.ListMailFolders(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv.SetDropNextCommand(true)
	if folders, err := p.ListMailFolders(context.Background()); err != nil || len(folders) != 1 {
		t.Fatalf("after a dropped session: %v, %v", folders, err)
	}
}

// Without UIDPLUS the server does not say which message it has just stored.
func TestIMAPAppendWithoutUIDPlusFindsItsOwnMessage(t *testing.T) {
	body := robustnessMail("<own@x>", "own")
	other := robustnessMail("<other@x>", "another message with a longer subject")
	var srv *imaptest.Server
	opts := imaptest.Options{
		NoUIDPlus: true,
		Mailboxes: []imaptest.Mailbox{{Name: "INBOX", Messages: []imaptest.Message{{UID: 1, Body: other}}}},
		FailAfterAppend: func(mailbox string, _ uint32) {
			// Another client delivers a message right after ours.
			srv.AddMessage(mailbox, imaptest.Message{Body: other})
		},
	}
	p, server := newRobustnessProvider(t, opts)
	srv = server
	result, err := p.AppendMailMessage(context.Background(), "/INBOX", bytes.NewReader(body), int64(len(body)), MailAppendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.UID != 2 || result.StoredSize != int64(len(body)) {
		t.Fatalf("result = UID %d with %d bytes, want UID 2 with %d bytes", result.UID, result.StoredSize, len(body))
	}
}

func TestVerifyStoredMailWithMalformedMIME(t *testing.T) {
	const head = "Message-ID: <m@x>\r\nSubject: m\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n"
	original := head + "--b\r\nContent-Type: text/plain\r\nbroken header line\r\n\r\ntext without an end"
	open := func(s string) func(context.Context) (io.ReadCloser, error) {
		return func(context.Context) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(s)), nil }
	}
	if _, err := DigestMailContent(strings.NewReader(original)); err == nil {
		t.Fatal("the test message is not malformed")
	}
	for name, tt := range map[string]struct {
		stored string
		want   error
	}{
		"unchanged":        {original, nil},
		"added header":     {"X-Server: 1\r\n" + original, nil},
		"only line breaks": {strings.ReplaceAll(original, "\r\n", "\n"), nil},
		"changed body":     {strings.Replace(original, "without", "with", 1), ErrIMAPContentMismatch},
		"truncated body":   {original[:len(original)-5], ErrIMAPContentMismatch},
		"changed subject":  {strings.Replace(original, "Subject: m", "Subject: n", 1), ErrIMAPContentMismatch},
	} {
		if _, err := VerifyStoredMail(context.Background(), open(tt.stored), open(original)); !errors.Is(err, tt.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tt.want)
		}
	}
}

func TestDecodeMailHeaderHasNoControlCharacters(t *testing.T) {
	for raw, want := range map[string]string{
		"a\x00b":                   "a\uFFFDb",
		"=?utf-8?Q?a=00b=0D=0Ac?=": "a\uFFFDb  c",
		"=?utf-8?Q?a=FFb?=":        "a\uFFFDb",
		"Grüße\tan alle":           "Grüße an alle",
	} {
		if got := decodeMailHeader(raw); got != want {
			t.Errorf("decodeMailHeader(%q) = %q, want %q", raw, got, want)
		}
	}
}
