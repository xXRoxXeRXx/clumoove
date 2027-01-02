package processor

import (
	"context"
	"strings"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/indexer"
	"backend/internal/storage"
)

func TestMailExportWithWronglyListedSize(t *testing.T) {
	raw := []byte("Message-ID: <1@example.test>\r\nSubject: Size\r\n\r\nBody\r\n")
	srv := imaptest.New(t, imaptest.Options{
		ServerNames:    []string{"src.example.test"},
		Users:          map[string]string{"alice@example.test": "secret"},
		Mailboxes:      []imaptest.Mailbox{{Name: "INBOX", Delimiter: '/', UIDValidity: 1, Messages: []imaptest.Message{{UID: 1, Body: raw}}}},
		ListedSizeFunc: func(body []byte) int { return len(body) + 7 },
	})
	key := strings.Repeat("k", 32)
	password, err := crypto.EncryptWithDomain("secret", key, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatal(err)
	}
	store := &memMailWorkflowStore{mig: &db.Migration{
		ID: "mig-1", SourceProvider: "imap", TargetProvider: "google", SourceURL: "imaps://src.example.test:993", TargetURL: "oauth://google",
		SourceUsername: "alice@example.test", SourcePasswordEncrypted: password, TargetDir: "/Export", SelectedMails: []string{"/INBOX"},
		ConflictStrategy: "SKIP", Threads: 1, Status: "INDEXING", DiscoveryGeneration: 1,
	}}
	idx, err := indexer.NewIndexer(indexer.Config{Migrations: store, EncryptionKey: key, Timeout: time.Minute, SourceFactory: imapSourceFactoryForServer(srv)})
	if err != nil {
		t.Fatal(err)
	}
	idx.Start(context.Background(), "mig-1")

	source := newTestIMAPClientForServer(t, srv, "src.example.test", "alice@example.test", "secret")
	target := newMemFileExportTarget(storage.VerificationCryptographicHash)
	proc := &Processor{migrations: store, tasks: store, workerID: "w"}
	messages := 0
	for _, task := range store.tasks {
		if task.Status != "PENDING" {
			continue
		}
		if err := proc.executeMigrationTransfer(context.Background(), store.mig, task, source, target, nil); err != nil {
			t.Fatal(err)
		}
		if task.IsDirectory() {
			continue
		}
		messages++
		if task.Status != "COMPLETED" || task.FileSize != int64(len(raw)) {
			t.Errorf("task = %s with %d bytes, want COMPLETED with the real %d", task.Status, task.FileSize, len(raw))
		}
	}
	if messages != 1 || len(target.files) != 1 {
		t.Fatalf("exported %d messages to %d files, want 1", messages, len(target.files))
	}
}
