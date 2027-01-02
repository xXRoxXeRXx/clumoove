package restore

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/storage"
)

func TestMailPlacementRules(t *testing.T) {
	meta := db.MailSnapshotMetadata{
		GmailMsgID:   1,
		Labels:       []string{"Work", `\Inbox`, `\Sent`},
		FolderLabels: map[string]string{"INBOX": `\Inbox`, "Work": "Work", "[Gmail]/Gesendet": `\Sent`, "[Gmail]/Alle Nachrichten": ""},
	}
	archived := db.MailSnapshotMetadata{GmailMsgID: 2, FolderLabels: map[string]string{"[Gmail]/Alle Nachrichten": ""}}
	const item = "INBOX/1-1.eml"
	tests := []struct {
		name  string
		rules mailPlacementRules
		meta  db.MailSnapshotMetadata
		want  []string
	}{
		{"other mailbox", mailPlacementRules{}, meta, []string{"/Work", "/INBOX", "/Sent"}},
		{"special folders of the target", mailPlacementRules{roles: map[string]string{storage.MailRoleSent: "/Gesendet"}}, meta, []string{"/Work", "/INBOX", "/Gesendet"}},
		{"mapping", mailPlacementRules{mapping: map[string]string{"/Work": "/Old/Job", "/[Gmail]/Gesendet": "/Out"}}, meta, []string{"/Old/Job", "/INBOX", "/Out"}},
		{"two folders merged by the mapping", mailPlacementRules{mapping: map[string]string{"/Work": "/INBOX"}}, meta, []string{"/INBOX", "/Sent"}},
		{"only one folder selected", mailPlacementRules{selected: []string{"Work"}}, meta, []string{"/Work"}},
		{"message selected", mailPlacementRules{selected: []string{"Work", item}}, meta, []string{"/Work", "/INBOX", "/Sent"}},
		{"All Mail selected", mailPlacementRules{selected: []string{"[Gmail]/Alle Nachrichten"}}, meta, []string{"/Work", "/INBOX", "/Sent"}},
		{"dated folder", mailPlacementRules{targetRoot: "/Restored"}, meta, []string{"/Restored/Work", "/Restored/INBOX", "/Restored/Sent"}},
		{"dated folder with mapping", mailPlacementRules{targetRoot: "/Restored", mapping: map[string]string{"/Work": "/Job"}}, meta, []string{"/Restored/Job", "/Restored/INBOX", "/Restored/Sent"}},
		{"archived", mailPlacementRules{}, archived, []string{"/Archive"}},
		{"archived with mapping", mailPlacementRules{mapping: map[string]string{"/[Gmail]/Alle Nachrichten": "/Keep"}}, archived, []string{"/Keep"}},
		{"archived in a dated folder", mailPlacementRules{targetRoot: "/Restored"}, archived, []string{"/Restored/Archive"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, place := range tt.rules.placements(item, tt.meta) {
				got = append(got, place.folder)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("folders = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGmailStorePlan(t *testing.T) {
	const allMail = "/[Gmail]/Alle Nachrichten"
	tests := []struct {
		name       string
		rules      mailPlacementRules
		labels     []string
		wantFolder string
		wantLabels []string
		wantLookIn []string
	}{
		{"sent mail keeps its kind", mailPlacementRules{}, []string{"Work", `\Sent`}, "/[Gmail]/Sent Mail", []string{"Work", `\Sent`}, []string{allMail, "/[Gmail]/Sent Mail"}},
		{"starred is only a view", mailPlacementRules{}, []string{`\Starred`}, allMail, []string{`\Starred`}, []string{allMail}},
		{"no label", mailPlacementRules{}, nil, "/[Gmail]/All Mail", nil, []string{allMail, "/[Gmail]/All Mail"}},
		{"mapped to another label", mailPlacementRules{mapping: map[string]string{"/INBOX": "/Old inbox"}}, []string{`\Inbox`}, "/Old inbox", []string{"Old inbox"}, []string{allMail, "/Old inbox"}},
		{"dated folder", mailPlacementRules{targetRoot: "/Restored"}, []string{`\Inbox`}, "/Restored/INBOX", []string{"Restored/INBOX"}, []string{"/Restored/INBOX"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.rules.targetIsGmail = true
			got := tt.rules.gmailPlan("INBOX/1-1.eml", db.MailSnapshotMetadata{Labels: tt.labels}, allMail)
			if got.folder != tt.wantFolder || !slices.Equal(got.labels, tt.wantLabels) || !slices.Equal(got.lookIn, tt.wantLookIn) {
				t.Fatalf("plan = %+v, want folder %q, labels %q, look in %q", got, tt.wantFolder, tt.wantLabels, tt.wantLookIn)
			}
		})
	}
}

func TestMailRestoreVerifiesContentWhenTheStoredSizeDiffers(t *testing.T) {
	received := time.Date(2026, 3, 10, 9, 15, 0, 0, time.UTC)
	body := []byte("From: bob@example.test\r\nSubject: Invoice\r\nDate: Tue, 10 Mar 2026 09:15:00 +0000\r\nMessage-ID: <v@example.test>\r\n\r\nPay 100 euros.\r\n")
	for _, tt := range []struct {
		name       string
		rewrite    func(string, []byte) []byte
		wantStatus string
		wantCode   string
	}{
		{"added header", func(_ string, b []byte) []byte { return append([]byte("X-Server: kept\r\n"), b...) }, "COMPLETED", ""},
		{"damaged text", func(_ string, b []byte) []byte { return bytes.Replace(b, []byte("100 euros"), []byte("1"), 1) }, "FAILED", "IMAP_CONTENT_MISMATCH"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := imaptest.New(t, imaptest.Options{
				Users:           map[string]string{"alice@example.test": "secret"},
				Mailboxes:       []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/', UIDValidity: 1}},
				RewriteBodyFunc: tt.rewrite,
			})
			repo, store := buildMailTestSnapshot(t, 1, "/Restored", "secret", []string{"INBOX"}, []mailTestMessageSpec{{
				folder: "/INBOX", relPath: "INBOX/1-1.eml", body: body, receivedAt: received, messageID: "<v@example.test>",
				sender: "bob@example.test", subject: "Invoice", sentDate: "Tue, 10 Mar 2026 09:15:00 +0000",
			}})
			coord := mustNewTestCoordinator(t, Config{
				Store:         store,
				EncryptionKey: encryptedTestSecret,
				PreviewTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (PreviewTargetClient, error) {
					return newTestIMAPTarget(t, server, "alice@example.test", "secret"), nil
				},
				RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
					return repo, nil
				},
				RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
					return newTestIMAPTarget(t, server, "alice@example.test", "secret"), nil
				},
			})
			runAllRestoreItems(t, coord)
			for _, it := range store.items {
				if !it.IsDir && (it.Status != tt.wantStatus || it.ErrorCode.String != tt.wantCode) {
					t.Fatalf("item = (%s, %q), want (%s, %q)", it.Status, it.ErrorCode.String, tt.wantStatus, tt.wantCode)
				}
			}
		})
	}
}
