package indexer

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"slices"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/storage"
)

func TestIndexerMailSelection(t *testing.T) {
	folder := func(name string, attrs ...string) imaptest.Mailbox {
		return imaptest.Mailbox{Name: name, Delimiter: '/', UIDValidity: 1, Attrs: attrs, Messages: []imaptest.Message{
			{UID: 1, Body: []byte("Message-ID: <" + name + "@x.test>\r\nSubject: " + name + "\r\n\r\nText\r\n")},
		}}
	}
	for _, tt := range []struct {
		name     string
		folders  []imaptest.Mailbox
		selected db.StringArray
		mapping  db.StringMap
		want     []string
	}{
		{
			name:     "a folder below a deselected one",
			folders:  []imaptest.Mailbox{folder("INBOX"), folder("INBOX/Trash"), folder("INBOX/Trash/Keep")},
			selected: db.StringArray{"/INBOX", "/INBOX/Trash/Keep"},
			mapping:  db.StringMap{"/INBOX": "/INBOX", "/INBOX/Trash": "/Trash", "/INBOX/Trash/Keep": "/Keep"},
			want:     []string{"/INBOX", "/INBOX/Trash/Keep"},
		},
		{
			name:     "spam and trash below a selected parent, without a mapping",
			folders:  []imaptest.Mailbox{folder("INBOX"), {Name: "[Gmail]", Delimiter: '/', UIDValidity: 1, Attrs: []string{`\Noselect`}}, folder("[Gmail]/Papierkorb", `\Trash`), folder("[Gmail]/Spam", `\Junk`), folder("[Gmail]/Gesendet", `\Sent`)},
			selected: db.StringArray{"/[Gmail]"},
			want:     []string{"/[Gmail]/Gesendet"},
		},
		{
			name:     "trash selected itself",
			folders:  []imaptest.Mailbox{folder("INBOX"), folder("INBOX/Trash")},
			selected: db.StringArray{"/INBOX", "/INBOX/Trash"},
			want:     []string{"/INBOX", "/INBOX/Trash"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := imaptest.New(t, imaptest.Options{
				TLSMode: imaptest.ModeImplicitTLS, ServerNames: []string{"src.example.test"},
				Users: map[string]string{"alice@example.test": "secret"}, Mailboxes: tt.folders,
			})
			const key = "0123456789abcdef0123456789abcdef"
			password, err := crypto.EncryptWithDomain("secret", key, crypto.ConnectionCredentialDomain(false))
			if err != nil {
				t.Fatal(err)
			}
			store := &memMailMigrationStore{mig: &db.Migration{
				ID: "mig", UserID: sql.NullString{String: "user", Valid: true}, SourceProvider: "imap", TargetProvider: "imap",
				SourceURL: "imaps://src.example.test:" + server.Port(), SourceUsername: "alice@example.test", SourcePasswordEncrypted: password,
				Status: "INDEXING", DiscoveryGeneration: 1, SelectedMails: tt.selected, MailFolderMapping: tt.mapping,
			}}
			idx, err := NewIndexer(Config{
				Migrations: store, EncryptionKey: key, Timeout: time.Minute,
				SourceFactory: func(_ context.Context, _, url, username, password string, _ ...storage.ProviderOption) (IndexSource, error) {
					return storage.NewIMAPProviderWithTransport(url, username, password, func(ctx context.Context, network, _ string) (net.Conn, error) {
						return (&net.Dialer{}).DialContext(ctx, network, server.Addr())
					}, server.CertPool())
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			idx.Start(context.Background(), "mig")

			var got []string
			for _, task := range store.tasks {
				if task.IsDirectory() {
					continue
				}
				var meta storage.FileMetadata
				if err := json.Unmarshal(task.Metadata, &meta); err != nil {
					t.Fatal(err)
				}
				got = append(got, meta.CustomProps["imap_folder"])
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("indexed folders = %q, want %q (status %s %s)", got, tt.want, store.mig.Status, store.mig.ErrorMessage.String)
			}
		})
	}
}
