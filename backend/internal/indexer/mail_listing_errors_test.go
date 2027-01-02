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

// escapingMailSource has a folder whose name leads out of the target.
type escapingMailSource struct{ failingMailIndexSource }

func (*escapingMailSource) ListMailFolders(context.Context) ([]storage.MailFolder, error) {
	return nil, nil
}

func (*escapingMailSource) GetDirectoryListing(_ context.Context, _, dir string) ([]storage.CloudResource, error) {
	if dir != "/" {
		return nil, nil
	}
	return []storage.CloudResource{{Path: "/../../outside", IsDir: true}, {Path: "/INBOX", IsDir: true}}, nil
}

func (*escapingMailSource) ListMailMessages(context.Context, string) ([]storage.MailMessage, error) {
	return nil, nil
}

func TestIndexerCreatesNoFolderOutsideTheTarget(t *testing.T) {
	store := indexMailSource(t, &escapingMailSource{}, "webdav", "/")
	if len(store.tasks) != 1 || store.tasks[0].FilePath != "/INBOX" {
		t.Errorf("%d tasks, want only the folder /INBOX", len(store.tasks))
	}
	if len(store.indexErrors) != 1 || store.indexErrors[0].Path != "/../../outside" {
		t.Errorf("index errors = %+v, want one for the hostile folder", store.indexErrors)
	}
}

func TestIndexerReportsMailFoldersThatCannotBeListed(t *testing.T) {
	store := indexMailSource(t, &unlistableMailSource{}, "imap", "/INBOX")
	var paths []string
	for _, e := range store.indexErrors {
		paths = append(paths, e.Path)
	}
	if len(paths) != 2 || paths[0] != "/" || paths[1] != "/INBOX" {
		t.Fatalf("index errors for %v, want / and /INBOX", paths)
	}
}

func indexMailSource(t *testing.T, source IndexSource, targetProvider, selected string) *memMailMigrationStore {
	t.Helper()
	const key = "0123456789abcdef0123456789abcdef"
	password, err := crypto.EncryptWithDomain("secret", key, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatal(err)
	}
	store := &memMailMigrationStore{mig: &db.Migration{
		ID: "mig-1", UserID: sql.NullString{String: "user-1", Valid: true},
		SourceProvider: "imap", TargetProvider: targetProvider, SourceURL: "imaps://src.example.test:993",
		SourceUsername: "alice@example.test", SourcePasswordEncrypted: password,
		Status: "INDEXING", DiscoveryGeneration: 1, SelectedMails: db.StringArray{selected},
	}}
	idx, err := NewIndexer(Config{
		Migrations: store, EncryptionKey: key, Timeout: time.Minute,
		SourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (IndexSource, error) {
			return source, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	idx.Start(context.Background(), "mig-1")
	return store
}
