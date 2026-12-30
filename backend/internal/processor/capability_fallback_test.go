package processor

import (
	"context"
	"testing"
	"time"

	"backend/internal/storage"
	"backend/internal/transfer"
)

// TestTransferRunSkipsMetadataForTargetsWithoutMetadataSupport runs both
// real per-caller policies against a target that cannot apply metadata.
func TestTransferRunSkipsMetadataForTargetsWithoutMetadataSupport(t *testing.T) {
	data := []byte("no metadata support")
	meta := storage.FileMetadata{ModifiedTime: time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC), Description: "note"}
	for name, policy := range map[string]*transfer.MetadataPolicy{"migration": &migrationMetadataPolicy, "sync": &syncMetadataPolicy} {
		t.Run(name, func(t *testing.T) {
			target := &memoryTransferProvider{files: map[string][]byte{}}
			if storage.SupportsMetadata(target) {
				t.Fatal("test target must not support metadata")
			}
			result, err := transfer.Run(transfer.Request{
				Context:       context.Background(),
				Source:        &streamOnlyTransferSource{data: data},
				Target:        target,
				ResourceType:  "files",
				SourcePath:    "/source",
				TargetPath:    "/target",
				FileSize:      int64(len(data)),
				UploadOptions: storage.UploadOptions{Metadata: meta},
				Metadata:      policy,
			})
			if err != nil {
				t.Fatalf("transfer.Run() error = %v, want the transfer to succeed", err)
			}
			if result.MetadataErr != nil {
				t.Fatalf("MetadataErr = %v, want nil for an unsupported target", result.MetadataErr)
			}
			if string(target.files["/target"]) != string(data) {
				t.Fatalf("uploaded %q, want %q", target.files["/target"], data)
			}
		})
	}
}
