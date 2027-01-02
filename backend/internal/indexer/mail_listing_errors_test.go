package indexer

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/storage"
)

// unlistableMailSource can read folders but not list them.
type unlistableMailSource struct{ failingMailIndexSource }

func (*unlistableMailSource) ListMailFolders(context.Context) ([]storage.MailFolder, error) {
	return nil, errors.New("LIST refused")
}

func (*unlistableMailSource) GetDirectoryListing(context.Context, string, string) ([]storage.CloudResource, error) {
	return nil, errors.New("LIST refused")
}

func TestIndexerReportsMailFoldersThatCannotBeListed(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	password, err := crypto.EncryptWithDomain("secret", key, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatal(err)
	}
	store := &memMailMigrationStore{mig: &db.Migration{
		ID: "mig-1", UserID: sql.NullString{String: "user-1", Valid: true},
		SourceProvider: "imap", TargetProvider: "imap", SourceURL: "imaps://src.example.test:993",
		SourceUsername: "alice@example.test", SourcePasswordEncrypted: password,
		Status: "INDEXING", DiscoveryGeneration: 1, SelectedMails: db.StringArray{"/INBOX"},
	}}
	idx, err := NewIndexer(Config{
		Migrations: store, EncryptionKey: key, Timeout: time.Minute,
		SourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (IndexSource, error) {
			return &unlistableMailSource{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	idx.Start(context.Background(), "mig-1")

	var paths []string
	for _, e := range store.indexErrors {
		paths = append(paths, e.Path)
	}
	if len(paths) != 2 || paths[0] != "/" || paths[1] != "/INBOX" {
		t.Fatalf("index errors for %v, want / and /INBOX", paths)
	}
}
