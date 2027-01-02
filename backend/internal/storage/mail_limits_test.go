package storage

import (
	"bufio"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
)

func TestGmailLabelsCannotInjectCommands(t *testing.T) {
	// A server sends a label as a literal with a line break in it.
	label := "\\X)\r\nG9 UID EXPUNGE 1:*"
	session := &imapGmailExtSession{br: bufio.NewReader(strings.NewReader(
		"* 1 FETCH (UID 7 X-GM-MSGID 9 X-GM-LABELS ({23}\r\n" + label + "))\r\n"))}
	line, err := session.readLine()
	if err != nil {
		t.Fatal(err)
	}
	_, meta, ok := parseGmailFetchLine(line)
	if !ok || len(meta.Labels) != 1 || meta.Labels[0] != label {
		t.Fatalf("labels = %q, %v; want the hostile label", meta.Labels, ok)
	}
	got := formatIMAPGmailLabels(append(meta.Labels, `\Inbox`, `\STARRED`, `\Custom) X`, "Work"))
	if strings.ContainsAny(got, "\r\n") {
		t.Errorf("formatted labels contain a line break: %q", got)
	}
	if want := ` \Inbox \STARRED "\\Custom) X" "Work"`; !strings.HasSuffix(got, want) || !strings.HasPrefix(got, `"\\X)`) {
		t.Errorf("formatted labels = %q, want unknown system labels in quotes", got)
	}
}

func TestGmailSessionRefusesCommandsWithLineBreaks(t *testing.T) {
	var sent strings.Builder
	session := &imapGmailExtSession{br: bufio.NewReader(strings.NewReader("")), bw: bufio.NewWriter(&sent)}
	for _, cmd := range []string{"NOOP\r\nG9 EXPUNGE", "NOOP\n", "NOOP\x00"} {
		if _, _, err := session.runCmd(cmd); !errors.Is(err, errIMAPCommandInvalid) {
			t.Errorf("runCmd(%q) error = %v", cmd, err)
		}
	}
	_ = session.bw.Flush()
	if sent.Len() != 0 {
		t.Errorf("sent %q, want nothing", sent.String())
	}
}

// endlessLine never sends a line break and counts what was read from it.
type endlessLine struct{ read int }

func (r *endlessLine) Read(p []byte) (int, error) {
	if r.read > 64<<20 {
		return 0, io.EOF
	}
	for i := range p {
		p[i] = 'a'
	}
	r.read += len(p)
	return len(p), nil
}

func TestEndlessLinesAreNotReadCompletely(t *testing.T) {
	const allowed = 2 << 20
	mail := &endlessLine{}
	if _, err := DigestMailContent(mail); !errors.Is(err, errMailHeaderTooLarge) || mail.read > allowed {
		t.Errorf("mail header: error %v after %d bytes", err, mail.read)
	}
	server := &endlessLine{}
	session := &imapGmailExtSession{br: bufio.NewReader(server)}
	if _, err := session.readLine(); !errors.Is(err, errLineTooLong) || server.read > allowed {
		t.Errorf("gmail response: error %v after %d bytes", err, server.read)
	}
	literals := &imapGmailExtSession{br: bufio.NewReader(strings.NewReader(strings.Repeat("{60000}\r\n"+strings.Repeat("a", 60000), 30)))}
	if _, err := literals.readLine(); !errors.Is(err, errLineTooLong) {
		t.Errorf("many literals: error %v", err)
	}
}

func TestReadBoundedLineKeepsReadStringBehavior(t *testing.T) {
	long := strings.Repeat("x", 100)
	br := bufio.NewReaderSize(strings.NewReader(long+"\nend"), 16)
	if line, err := readBoundedLine(br, 101); line != long+"\n" || err != nil {
		t.Errorf("line = %q, %v", line, err)
	}
	if line, err := readBoundedLine(br, 101); line != "end" || err != io.EOF {
		t.Errorf("last line = %q, %v", line, err)
	}
}

func TestDigestMailContentLimitsPartCount(t *testing.T) {
	message := func(parts int) io.Reader {
		return strings.NewReader("Content-Type: multipart/mixed; boundary=b\r\n\r\n" + strings.Repeat("--b\r\n\r\nx\r\n", parts) + "--b--\r\n")
	}
	digest, err := DigestMailContent(message(500))
	if err != nil || len(digest.TextParts) != 500 {
		t.Errorf("500 parts: %d, %v", len(digest.TextParts), err)
	}
	if _, err := DigestMailContent(message(maxMIMEParts + 1)); err == nil {
		t.Error("a message with too many parts was accepted")
	}
}

func TestFetchedMailHeadersAreTruncated(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	const size = 4 << 20
	go func() {
		defer server.Close()
		br := bufio.NewReader(server)
		_, _ = io.WriteString(server, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			tag, _, _ := strings.Cut(line, " ")
			if strings.Contains(line, "FETCH") {
				for _, uid := range []string{"1", "2"} {
					_, _ = io.WriteString(server, "* "+uid+" FETCH (UID "+uid+" RFC822.SIZE 9 BODY[HEADER.FIELDS (\"Message-ID\" \"Date\" \"From\" \"Subject\")] {4194304}\r\nSubject: hi\r\nX: ")
					_, _ = io.WriteString(server, strings.Repeat("a", size-16)+")\r\n")
				}
			}
			_, _ = io.WriteString(server, tag+" OK done\r\n")
		}
	}()
	messages := fetchIdentitiesForTest(t, client)
	if len(messages) != 2 {
		t.Fatalf("%d messages, want 2", len(messages))
	}
	for _, msg := range messages {
		if got := len(msg.BodySection[0].Bytes); got != maxMailIdentityBytes {
			t.Errorf("kept %d header bytes, want %d", got, maxMailIdentityBytes)
		}
		if identity := mailIdentityOf(msg); identity.Subject != "hi" || identity.Size != 9 {
			t.Errorf("identity = %+v", identity)
		}
	}
}
