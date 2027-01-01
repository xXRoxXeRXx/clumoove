package backup

import (
	"context"
	"crypto/sha256"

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
	default:
		return fileChangeDetector{}
	}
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
