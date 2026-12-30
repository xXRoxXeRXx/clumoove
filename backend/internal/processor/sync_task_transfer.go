package processor

import (
	"context"
	"database/sql"

	"backend/internal/db"
	"backend/internal/storage"
	"backend/internal/throttle"
	"backend/internal/transfer"
)

// syncTransfer is the provider-facing input for one sync upload/download task.
type syncTransfer struct {
	Task           *db.Task
	Source         inspectingTransferSource
	Target         syncTransferTarget
	SourceProvider string
	TargetProvider string
	SourcePath     string
	TargetPath     string
	Throttler      *throttle.MigrationThrottler
	Progress       chan<- int64
}

// executeSyncTransfer copies one file for a sync task through the shared
// transfer package and records the stream hashes on the task. Task lifecycle
// persistence stays with the caller.
//
// Deliberate differences from the former inline implementation: the source
// modification time is read once before the upload and reused for the upload
// options and for metadata; metadata is applied after the target size check;
// size verification uses the upload receipt's resource ID when one is returned;
// and non-fatal metadata failures are logged.
func executeSyncTransfer(ctx context.Context, tr syncTransfer) error {
	task, tgtClient, tgtPath := tr.Task, tr.Target, tr.TargetPath

	uploadOpts := storage.UploadOptions{Overwrite: true}
	if srcRes, err := tr.Source.InspectResource(ctx, task.ResourceType, tr.SourcePath); err == nil && !srcRes.LastModified.IsZero() {
		uploadOpts.Metadata = storage.FileMetadata{ModifiedTime: srcRes.LastModified}
	}

	// Sync updates may replace an existing destination; stage via ".tmp" only
	// when the target provider supports atomic rename.
	req := withStagedOverwrite(transfer.Request{
		Context:        ctx,
		Source:         tr.Source,
		Target:         tgtClient,
		SourceProvider: tr.SourceProvider,
		TargetProvider: tr.TargetProvider,
		ResourceType:   task.ResourceType,
		SourcePath:     tr.SourcePath,
		UploadOptions:  uploadOpts,
		FileSize:       task.FileSize,
		SourceHash:     task.SourceHash.String,
		Throttler:      tr.Throttler,
		Progress:       tr.Progress,
		Metadata:       &syncMetadataPolicy,
	}, tgtClient, tgtPath, task.ID, true)
	result, err := transfer.Run(req)
	if err != nil {
		return err
	}

	workerHash := result.WorkerHash()
	logNonFatalMetadataError(task.ID, tr.TargetProvider, result.MetadataErr)
	task.WorkerHash = sql.NullString{String: workerHash, Valid: true}
	task.TargetHash = sql.NullString{String: workerHash, Valid: true}
	if task.ResourceType != "files" || task.IsDirectory() {
		task.ChecksumVerified = true
	} else if tgtClient.VerificationMode() == storage.VerificationSizeOnly {
		// Size was already verified by transfer.Run.
		task.ChecksumVerified = true
	} else if tgtClient.VerificationMode() == storage.VerificationCryptographicHash {
		tryInlineHashVerify(ctx, task, tgtClient, task.ResourceType, tgtPath, "")
	}
	return nil
}
