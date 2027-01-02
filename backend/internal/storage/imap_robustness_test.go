package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"backend/internal/imaptest"
)

const robustnessUser = "user@example.test"

func newRobustnessProvider(t *testing.T, opts imaptest.Options) (*IMAPProvider, *imaptest.Server) {
	t.Helper()
	opts.Users = map[string]string{robustnessUser: "secret"}
	srv := imaptest.New(t, opts)
	p := newTestIMAPProvider(t, "imaps://localhost:"+srv.Port(), robustnessUser, "secret", srv)
	t.Cleanup(func() { _ = p.Close() })
	return p, srv
}

func robustnessMail(id, subject string) []byte {
	return []byte("Message-ID: " + id + "\r\nDate: Mon, 06 Jan 2025 10:00:00 +0000\r\nFrom: a@example.test\r\nSubject: " + subject + "\r\n\r\nBody\r\n")
}

func TestIMAPLimitsAreNotCredentialErrors(t *testing.T) {
	for _, refusal := range []string{
		"[ALERT] Too many simultaneous connections. (Failure)",
		"[OVERQUOTA] Account exceeded command or bandwidth limits. (Failure)",
	} {
		p, _ := newRobustnessProvider(t, imaptest.Options{LoginRefusal: refusal})
		_, err := p.Connect(context.Background())
		if !errors.Is(err, ErrIMAPRateLimit) || errors.Is(err, ErrIMAPAuth) {
			t.Errorf("%q: err = %v, want only ErrIMAPRateLimit", refusal, err)
		}
	}
	p, _ := newRobustnessProvider(t, imaptest.Options{LoginRefusal: "[ALERT] Too many simultaneous connections."})
	_, err := p.Connect(context.Background())
	if delay := IMAPRateLimitDelay(err); delay != imapConnectionLimitDelay {
		t.Errorf("delay = %v, want %v", delay, imapConnectionLimitDelay)
	}
}

func TestIMAPOversizedMessageIsRejectedAlone(t *testing.T) {
	p, _ := newRobustnessProvider(t, imaptest.Options{
		Mailboxes:         []imaptest.Mailbox{{Name: "INBOX"}},
		RejectMessageFunc: func(string, []byte) (bool, string) { return true, "Message size limit exceeded for 'private subject'" },
	})
	body := "Subject: x\r\n\r\ny"
	_, err := p.AppendMailMessage(context.Background(), "/INBOX", strings.NewReader(body), int64(len(body)), MailAppendOptions{})
	if !errors.Is(err, ErrIMAPMessageTooLarge) || !errors.Is(err, ErrPermanentTransfer) || errors.Is(err, ErrIMAPRateLimit) {
		t.Fatalf("err = %v, want ErrIMAPMessageTooLarge", err)
	}
	if strings.Contains(err.Error(), "private") {
		t.Fatalf("server text leaked: %v", err)
	}
}

func TestIMAPStreamKnowsRealSize(t *testing.T) {
	body := robustnessMail("<1@x>", "a")
	for _, delta := range []int{-7, 7} {
		p, _ := newRobustnessProvider(t, imaptest.Options{
			Mailboxes:      []imaptest.Mailbox{{Name: "INBOX", Messages: []imaptest.Message{{Body: body}}}},
			ListedSizeFunc: func(b []byte) int { return len(b) + delta },
		})
		msgs, err := p.ListMailMessages(context.Background(), "/INBOX")
		if err != nil || len(msgs) != 1 {
			t.Fatalf("list = %v, %v", msgs, err)
		}
		stream, err := p.StreamMailMessage(context.Background(), msgs[0].Mailbox, msgs[0].UIDValidity, msgs[0].UID)
		if err != nil {
			t.Fatal(err)
		}
		size := MailStreamSize(stream, msgs[0].Size)
		got, err := io.ReadAll(stream)
		if err != nil || int64(len(got)) != size || size == msgs[0].Size {
			t.Fatalf("announced %d, read %d, listed %d, err %v", size, len(got), msgs[0].Size, err)
		}
	}
}

func TestIMAPAppendWithWrongSizeFailsFastAndRecovers(t *testing.T) {
	p, srv := newRobustnessProvider(t, imaptest.Options{Mailboxes: []imaptest.Mailbox{{Name: "INBOX"}}})
	body := string(robustnessMail("<1@x>", "a"))
	for _, announced := range []int{len(body) + 50, len(body) - 5} {
		done := make(chan error, 1)
		go func() {
			_, err := p.AppendMailMessage(context.Background(), "/INBOX", strings.NewReader(body), int64(announced), MailAppendOptions{})
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("announced %d: append succeeded", announced)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("announced %d: append hangs", announced)
		}
	}
	if _, err := p.AppendMailMessage(context.Background(), "/INBOX", strings.NewReader(body), int64(len(body)), MailAppendOptions{}); err != nil {
		t.Fatalf("append after a broken one: %v", err)
	}
	if mb, _ := srv.GetMailbox("INBOX"); len(mb.Messages) != 1 {
		t.Fatalf("stored %d messages, want 1", len(mb.Messages))
	}
}

func TestIMAPStreamReportsRenumberedFolder(t *testing.T) {
	p, srv := newRobustnessProvider(t, imaptest.Options{
		Mailboxes: []imaptest.Mailbox{{Name: "INBOX", UIDValidity: 5, Messages: []imaptest.Message{{Body: robustnessMail("<1@x>", "a")}}}},
	})
	if _, err := p.StreamMailMessage(context.Background(), "INBOX", 5, 99); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrIMAPUIDValidityChanged) {
		t.Fatalf("deleted message: err = %v", err)
	}
	srv.SetUIDValidity("INBOX", 6)
	if _, err := p.StreamMailMessage(context.Background(), "INBOX", 5, 1); !errors.Is(err, ErrIMAPUIDValidityChanged) {
		t.Fatalf("renumbered folder: err = %v", err)
	}
}

func TestIMAPDuplicateLookupFetchesOnlyCandidates(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("search refused=%v", refuse), func(t *testing.T) {
			var msgs []imaptest.Message
			for i := range 20 {
				msgs = append(msgs, imaptest.Message{Body: robustnessMail(fmt.Sprintf("<%02d@x>", i), fmt.Sprintf("s%02d", i))})
			}
			noID := []byte("Date: Mon, 06 Jan 2025 10:00:00 +0000\r\nFrom: a@example.test\r\nSubject: none\r\n\r\nlonger body without an ID\r\n")
			msgs = append(msgs, imaptest.Message{Body: noID})
			p, _ := newRobustnessProvider(t, imaptest.Options{Mailboxes: []imaptest.Mailbox{{Name: "INBOX", Messages: msgs}}, RefuseSearch: refuse})

			const date = "Mon, 06 Jan 2025 10:00:00 +0000"
			for _, tc := range []struct {
				q    MailDuplicateQuery
				want bool
			}{
				{MailDuplicateQuery{MessageID: "<07@x>", Date: date, From: "a@example.test", Subject: "s07"}, true},
				{MailDuplicateQuery{MessageID: "<07@x>", Date: date, From: "a@example.test", Subject: "other"}, false},
				{MailDuplicateQuery{MessageID: "<99@x>", Date: date, From: "a@example.test", Subject: "s07"}, false},
				{MailDuplicateQuery{Date: date, From: "a@example.test", Subject: "none", Size: int64(len(noID))}, true},
				{MailDuplicateQuery{Date: date, From: "a@example.test", Subject: "none", Size: int64(len(noID)) + 1}, false},
			} {
				got, err := p.FindMailDuplicate(context.Background(), "/INBOX", tc.q)
				if err != nil || got != tc.want {
					t.Errorf("FindMailDuplicate(%+v) = %v, %v; want %v", tc.q, got, err, tc.want)
				}
			}
			if !refuse {
				p.mu.Lock()
				candidates, err := p.searchDuplicateCandidatesLocked(MailDuplicateQuery{MessageID: "<07@x>"})
				p.mu.Unlock()
				if nums, ok := candidates.Nums(); err != nil || !ok || len(nums) != 1 {
					t.Errorf("candidates = %v, %v; want one message", candidates, err)
				}
			}
		})
	}
}

func TestGmailLabelFailureIsNotReadAsUnlabelled(t *testing.T) {
	p, srv := newRobustnessProvider(t, imaptest.Options{
		GmailExtensions: true,
		Mailboxes:       []imaptest.Mailbox{{Name: "[Gmail]/All Mail", Attrs: []string{`\All`}, Messages: []imaptest.Message{{Body: robustnessMail("<1@x>", "a"), GmailMsgID: 7, Labels: []string{"Work"}}}}},
	})
	if _, err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := p.fetchGmailMetaLocked(context.Background(), "[Gmail]/All Mail", "1:*"); err != nil {
		t.Fatal(err)
	}
	srv.SetRateLimit(true, "[OVERQUOTA] Account exceeded command or bandwidth limits.")
	if _, err := p.fetchGmailMetaLocked(context.Background(), "[Gmail]/All Mail", "1:*"); !errors.Is(err, ErrIMAPRateLimit) {
		t.Fatalf("err = %v, want ErrIMAPRateLimit", err)
	}
}

func TestParseMailHeadersDecodesLegacyCharsets(t *testing.T) {
	for raw, want := range map[string]string{
		"=?windows-1252?Q?Preis_=80_5?=":     "Preis € 5",
		"=?iso-8859-15?Q?=A4_Gr=FC=DFe?=":    "€ Grüße",
		"=?ISO-2022-JP?B?GyRCRnxLXBsoQg==?=": "日本",
		"Gr\xfc\xdfe":                        "Grüße",
		"=?unknown-charset?Q?abc?=":          "=?unknown-charset?Q?abc?=",
	} {
		if _, _, _, got := ParseMailHeaders([]byte("Subject: " + raw + "\r\n\r\n")); got != want {
			t.Errorf("subject %q = %q, want %q", raw, got, want)
		}
	}
}

func TestIMAPCreatesFolderNamesForServerLayout(t *testing.T) {
	p, srv := newRobustnessProvider(t, imaptest.Options{
		DefaultDelimiter: '.', NamespacePrefix: "INBOX.",
		Mailboxes: []imaptest.Mailbox{{Name: "INBOX"}, {Name: "INBOX.Sent"}},
	})
	ctx := context.Background()
	for folder, want := range map[string]string{
		"/Invoices example.com/2024": "INBOX.Invoices example_com.2024",
		"/INBOX/Sent":                "INBOX.Sent",
	} {
		if err := p.CreateDirectory(ctx, "mails", folder); err != nil {
			t.Fatalf("CreateDirectory(%s): %v", folder, err)
		}
		if _, ok := srv.GetMailbox(want); !ok {
			t.Errorf("%s: folder %q missing in %+v", folder, want, srv.Mailboxes())
		}
		body := string(robustnessMail("<"+want+">", "a"))
		if _, err := p.AppendMailMessage(ctx, folder, strings.NewReader(body), int64(len(body)), MailAppendOptions{}); err != nil {
			t.Errorf("append to %s: %v", folder, err)
		}
	}
}

func TestIMAPFolderSizes(t *testing.T) {
	body := robustnessMail("<1@x>", "a")
	for _, caps := range [][]string{nil, {"STATUS=SIZE"}} {
		p, _ := newRobustnessProvider(t, imaptest.Options{
			Capabilities: caps,
			Mailboxes:    []imaptest.Mailbox{{Name: "INBOX", Messages: []imaptest.Message{{Body: body}, {Body: body}}}, {Name: "Empty"}},
		})
		sizes, err := p.MailFolderSizes(context.Background(), []string{"/INBOX", "/Empty"})
		if err != nil || sizes["/INBOX"] != int64(2*len(body)) || sizes["/Empty"] != 0 {
			t.Errorf("caps %v: sizes = %v, %v", caps, sizes, err)
		}
	}
}

func TestIMAPListReconnectsAfterDroppedSession(t *testing.T) {
	p, _ := newRobustnessProvider(t, imaptest.Options{
		Mailboxes: []imaptest.Mailbox{{Name: "INBOX", Messages: []imaptest.Message{{Body: robustnessMail("<1@x>", "a")}}}},
	})
	if _, err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = p.conn.Close()
	msgs, err := p.ListMailMessages(context.Background(), "/INBOX")
	if err != nil || len(msgs) != 1 {
		t.Fatalf("list after dropped session = %v, %v", msgs, err)
	}
}
