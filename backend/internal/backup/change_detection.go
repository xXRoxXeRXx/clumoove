package backup

import (
	"context"
	"crypto/sha256"
	"encoding/json"

	"backend/internal/db"
	"backend/internal/storage"
)

type sourceInspector interface {
	InspectResource(ctx context.Context, resourceType, path string) (storage.CloudResource, error)
}

// changeDetector decides whether a scanned item is unchanged since the previous
// valid snapshot and can reuse its catalogued hash and blocks without
// re-downloading the content from the source.
type changeDetector interface {
	Reusable(ctx context.Context, source sourceInspector, resourceType string, item scannedFile, previous map[string]db.BackupSnapshotCatalogItem) (db.BackupSnapshotCatalogItem, bool)
}

func changeDetectorFor(resourceType string) changeDetector {
	switch resourceType {
	case "mails":
		return mailChangeDetector{}
	default:
		return fileChangeDetector{}
	}
}

type mailChangeDetector struct{}

// Reusable recognises an unchanged mail message solely by (folder, UIDVALIDITY,
// UID) from the previous snapshot catalog without issuing any per-message
// request to the IMAP server. Because message content is immutable under a
// given UID identity, flags/keywords updates from the current folder scan are
// recorded on the new snapshot item while reusing the stored content blocks.
func (mailChangeDetector) Reusable(_ context.Context, _ sourceInspector, _ string, item scannedFile, previous map[string]db.BackupSnapshotCatalogItem) (db.BackupSnapshotCatalogItem, bool) {
	if item.mail == nil || len(previous) == 0 {
		return db.BackupSnapshotCatalogItem{}, false
	}
	prev, ok := previous[item.relativePath]
	if !ok || prev.FileSHA256 == [sha256.Size]byte{} || (prev.SizeBytes > 0 && len(prev.BlockIDs) == 0) {
		return db.BackupSnapshotCatalogItem{}, false
	}
	if len(prev.Metadata) == 0 {
		return db.BackupSnapshotCatalogItem{}, false
	}
	var prevMeta db.MailSnapshotMetadata
	if err := json.Unmarshal(prev.Metadata, &prevMeta); err != nil {
		return db.BackupSnapshotCatalogItem{}, false
	}
	if prevMeta.Folder != item.mail.folder ||
		prevMeta.UIDValidity != item.mail.uidValidity ||
		prevMeta.UID != item.mail.uid {
		return db.BackupSnapshotCatalogItem{}, false
	}
	return prev, true
}

type fileChangeDetector struct{}

func (fileChangeDetector) Reusable(ctx context.Context, source sourceInspector, resourceType string, file scannedFile, previous map[string]db.BackupSnapshotCatalogItem) (db.BackupSnapshotCatalogItem, bool) {
	prev, ok := previous[file.relativePath]
	if !ok || !fileCatalogEntryMatches(file, prev) {
		return db.BackupSnapshotCatalogItem{}, false
	}
	// Note: InspectResource is called per reusable file to prevent TOCTOU mutations between
	// scan/listing and reuse. For large snapshots with many unchanged files, this incurs O(N)
	// lightweight provider round-trips.
	current, err := source.InspectResource(ctx, resourceType, file.sourcePath)
	if err != nil || !sameSource(file, current) {
		return db.BackupSnapshotCatalogItem{}, false
	}
	return prev, true
}

func fileCatalogEntryMatches(file scannedFile, prev db.BackupSnapshotCatalogItem) bool {
	return !file.mtime.IsZero() &&
		!prev.Mtime.IsZero() &&
		prev.Mtime.Equal(file.mtime) &&
		prev.SizeBytes == file.size &&
		(file.size == 0 || len(prev.BlockIDs) > 0) &&
		prev.FileSHA256 != [sha256.Size]byte{}
}
