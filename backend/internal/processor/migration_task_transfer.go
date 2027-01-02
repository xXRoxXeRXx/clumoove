package processor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"

	"backend/internal/db"
	"backend/internal/storage"
	"backend/internal/targetpath"
	"backend/internal/throttle"
	"backend/internal/transfer"
)

type inspectingTransferSource interface {
	InspectResource(ctx context.Context, resourceType, path string) (storage.CloudResource, error)
	transfer.Source
}

type migrationTarget interface {
	syncDirCreator
	syncTransferTarget
}

// executeMigrationTransfer owns the destination preparation, provider transfer,
// integrity bookkeeping for one claimed task. Terminal persistence belongs to
// the outcome stage.
func (p *Processor) executeMigrationTransfer(ctx context.Context, mig *db.Migration, task *db.Task, sourceClient inspectingTransferSource, targetClient migrationTarget, migrationThrottler *throttle.MigrationThrottler) (err error) {
	// Update task status to RUNNING in DB.
	task.Status = "RUNNING"
	if err := p.tasks.UpdateClaimedTaskStatus(ctx, task); err != nil {
		processorLogf("[Worker %s] Failed to mark task %s RUNNING: %v", p.workerID, task.ID, err)
		return fmt.Errorf("failed to mark task running: %w", markDatabaseError(err))
	}

	var moveDeleter fileDeleter
	if fileManagerTransferOperation(mig.PickerSessionID) == "move" && task.ResourceType == "files" {
		deleter, ok := sourceClient.(fileDeleter)
		if !ok {
			return fmt.Errorf("%w: source provider does not support deleting files after move", storage.ErrPermanentTransfer)
		}
		moveDeleter = deleter
	}

	// Skip read-only system or app-generated calendar/contact collections.
	// Never apply this check to mails, where INBOX/Trash are valid mail folders.
	if (task.ResourceType == "calendars" || task.ResourceType == "contacts") && storage.IsSystemOrAppGeneratedPath(task.FilePath) {
		return p.skipMigrationTask(ctx, task, "Skipped read-only system or app-generated collection (SKIP)")
	}
	// Existing jobs may have been indexed before non-transferable item exclusion
	// was introduced, or queued manually. Inspect once and reuse LastModified.
	var inspectedSource *storage.CloudResource
	if task.ResourceType == "files" && (mig.SourceProvider == "onedrive" || mig.SourceProvider == "sharepoint" || mig.SourceProvider == "box") {
		if resource, inspectErr := sourceClient.InspectResource(ctx, task.ResourceType, task.FilePath); inspectErr == nil {
			inspectedSource = &resource
			if reason, skip := resource.NonTransferableReason(); skip {
				return p.skipMigrationTask(ctx, task, reason)
			}
		}
	}

	// Handle directory creation tasks (action == "mkdir").
	// These are emitted by the indexer for every directory encountered so that
	// empty directories are created on the target. We skip the full
	// download/upload pipeline and just call CreateDirectory.
	var taskMeta map[string]interface{}
	if task.Metadata != nil {
		if err := json.Unmarshal(task.Metadata, &taskMeta); err != nil {
			processorLogf("[Worker] Failed to parse task metadata for task %s: %v", task.ID, err)
			return fmt.Errorf("failed to parse task metadata: %w", err)
		}
	}
	action, _ := taskMeta["action"].(string)
	if action == "mkdir" || strings.HasSuffix(task.FilePath, "/") {
		targetPath := task.FilePath
		targetResourceType := task.ResourceType
		if task.ResourceType == "files" {
			res, err := targetpath.Resolve(ctx, targetpath.Request{
				SourcePath:     migrationSourceRelativePath(task.FilePath, task.Metadata, mig.SourceProvider),
				TargetDir:      mig.TargetDir,
				TargetProvider: mig.TargetProvider,
				ResourceType:   task.ResourceType,
				IsDir:          true,
				Lister:         targetClient,
			})
			if err != nil {
				return fmt.Errorf("failed to resolve directory target path: %w", err)
			}
			if res.Skipped() {
				if res.SkipKind == targetpath.SkipCaseCollision {
					processorLogf("[Worker] Directory case collision detected: %s (%s)", res.TargetPath, res.SkipReason)
				}
				return p.skipMigrationDirectoryTask(ctx, task, res.SkipReason)
			}
			targetPath = res.TargetPath
		} else if task.ResourceType == "mails" {
			if mapped, ok := taskMeta["imap_target_folder"].(string); ok && strings.TrimSpace(mapped) != "" {
				targetPath = storage.NormalizeMailFolderPath(mapped)
			} else {
				targetPath = storage.ResolveMailTargetFolder(task.FilePath, mig.MailFolderMapping)
			}
			if !storage.IsMailProvider(mig.TargetProvider) {
				targetResourceType = "files"
				res, err := targetpath.Resolve(ctx, targetpath.Request{
					SourcePath:     targetPath,
					TargetDir:      mig.TargetDir,
					TargetProvider: mig.TargetProvider,
					ResourceType:   "files",
					IsDir:          true,
					Lister:         targetClient,
				})
				if err != nil {
					return fmt.Errorf("failed to resolve mail export directory target path: %w", err)
				}
				if res.Skipped() {
					return p.skipMigrationDirectoryTask(ctx, task, res.SkipReason)
				}
				targetPath = res.TargetPath
			}
		}
		if err := targetClient.CreateDirectory(ctx, targetResourceType, targetPath); err != nil {
			return fmt.Errorf("failed to create directory %s on target: %w", targetPath, err)
		}
		return p.completeMigrationDirectoryTask(ctx, mig, task)
	}

	if task.ResourceType == "mails" {
		if !storage.IsMailProvider(mig.TargetProvider) {
			return p.executeMailExportTransfer(ctx, mig, task, sourceClient, targetClient, migrationThrottler)
		}
		return p.executeMailMigrationTransfer(ctx, mig, task, sourceClient, targetClient, migrationThrottler)
	}

	// 3. Target Path & Conflict Resolution
	var deleteAfterUpload bool // set true by OVERWRITE: delete original only after upload succeeds
	targetPath := task.FilePath
	targetPathPersisted := task.ResolvedTargetPath != ""
	lockPath := task.FilePath
	if task.ResourceType == "files" {
		lockPath = EffectiveTargetPath(task, mig.TargetDir, mig.SourceProvider, mig.TargetProvider)
	}

	// Synchronize parallel worker threads operating on the exact same target path
	unlockTarget := p.lockTargetFile(targetLockKey(lockPath, mig.TargetProvider))
	defer unlockTarget()

	if task.ResourceType == "files" {
		claims := &targetClaims{
			proc: p, target: targetClient, lease: task.Lease(), provider: mig.TargetProvider, resourceType: task.ResourceType, planned: lockPath,
			reservePlanned: mig.ConflictStrategy == "RENAME" && !storage.UsesNativeDuplicateDetection(targetClient),
		}
		defer claims.release() // held until the upload has finished
		res, err := targetpath.Resolve(ctx, targetpath.Request{
			SourcePath:               migrationSourceRelativePath(task.FilePath, task.Metadata, mig.SourceProvider),
			TargetDir:                mig.TargetDir,
			TargetProvider:           mig.TargetProvider,
			ConflictStrategy:         mig.ConflictStrategy,
			ResourceType:             task.ResourceType,
			PersistedPath:            task.ResolvedTargetPath,
			Target:                   targetClient,
			Lister:                   targetClient,
			Reservations:             claims,
			NativeDuplicateDetection: storage.UsesNativeDuplicateDetection(targetClient),
		})
		if err != nil {
			if isWebDAVSystemConflict(err) {
				return p.skipMigrationTask(ctx, task, fmt.Sprintf("Target file existence check skipped (WebDAV system conflict): %v", err))
			}
			return err
		}
		if res.CaseCollisionErr != nil {
			processorLogf("Warning: case collision check failed: %v", res.CaseCollisionErr)
		}
		if res.CaseCollisionWith != "" {
			processorLogf("[COLLISION] %s: case collision with \"%s\" → \"%s\"",
				task.ID, res.CaseCollisionWith, path.Base(res.TargetPath))
		}
		if res.Skipped() {
			return p.skipMigrationTask(ctx, task, res.SkipReason)
		}
		targetPath = res.TargetPath
		deleteAfterUpload = res.OverwriteExisting

		// Directory tasks are queued independently and can run after a file task.
		// Ensure the destination hierarchy here as well, so parallel scheduling
		// cannot make an upload fail merely because its parent has not been created.
		if err := targetClient.CreateParentDirectories(ctx, task.ResourceType, targetPath); err != nil {
			return fmt.Errorf("failed to create target directories: %w", err)
		}
	} else {
		// The database and API allow only SKIP, OVERWRITE, and RENAME, but retain
		// this guard for legacy rows and direct database writes.
		if !db.ValidConflictStrategy(mig.ConflictStrategy) {
			return fmt.Errorf("invalid migration conflict strategy %q", mig.ConflictStrategy)
		}
		if !targetPathPersisted && !storage.UsesNativeDuplicateDetection(targetClient) {
			exists, _, err := targetClient.FileExists(ctx, task.ResourceType, targetPath)
			if err != nil {
				if isWebDAVSystemConflict(err) {
					return p.skipMigrationTask(ctx, task, fmt.Sprintf("Target file existence check skipped (WebDAV system conflict): %v", err))
				}
				return fmt.Errorf("failed to check if target file exists: %w", err)
			}
			if exists {
				// Calendars and contacts are always overwritten: they are dynamic data and
				// a SKIP would silently leave stale entries from a previous failed run.
				if err := targetClient.DeleteFile(ctx, task.ResourceType, targetPath); err != nil {
					if isWebDAVSystemConflict(err) {
						return p.skipMigrationTask(ctx, task, fmt.Sprintf("Skipped calendar/contact entry: %v", err))
					}
					return fmt.Errorf("failed to delete existing calendar/contact entry for overwrite: %w", err)
				}
			}
		}
	}

	// A stored path differs only if another task owns it, which can happen to
	// tasks that stored theirs before reservations existed.
	if task.ResourceType == "files" && targetPath != task.ResolvedTargetPath {
		// Persist the fully resolved destination before any upload. file_path is
		// deliberately immutable: retries must continue to download it from the
		// source while reusing this chosen target, and deferred verification must
		// not apply TargetDir a second time.
		if err := p.tasks.UpdateClaimedTaskResolvedTargetPath(ctx, task.Lease(), targetPath); err != nil {
			return fmt.Errorf("persist resolved target path: %w", markDatabaseError(err))
		}
		task.ResolvedTargetPath = targetPath
	}

	// 4. Download and Upload stream. The provider-facing pipeline is isolated in
	// transfer.Run below; lifecycle, conflict handling, and persistence stay here.
	// Providers without atomic-rename support (e.g. S3, Immich) write the
	// file to its final name during upload (via withStagedOverwrite), so the
	// ".tmp" suffix is never applied or leaked into logs/task bookkeeping.
	held, progressChan, stopProgress := p.startMigrationProgressReporter(ctx, mig.ID, task.Lease())
	defer stopProgress()
	defer func() { err = held.Explain(err) }()
	ctx = held.Context()

	var transferMeta storage.FileMetadata
	if task.Metadata != nil {
		_ = json.Unmarshal(task.Metadata, &transferMeta)
	}
	if transferMeta.ModifiedTime.IsZero() {
		if inspectedSource != nil {
			transferMeta.ModifiedTime = inspectedSource.LastModified
		} else if srcInfo, inspectErr := sourceClient.InspectResource(ctx, task.ResourceType, task.FilePath); inspectErr != nil {
			processorLogf("Warning: could not fetch source mtime for %s: %v (timestamp may be inaccurate)", task.FilePath, inspectErr)
		} else {
			transferMeta.ModifiedTime = srcInfo.LastModified
		}
	}
	if task.ResourceType != "files" && transferMeta.CustomProps != nil {
		if dropped := transferMeta.CustomProps["outlook_dropped_properties"]; dropped != "" {
			processorLogf("[OUTLOOK_MAPPING] %s %s: dropped unmappable properties: %s", task.ResourceType, task.FilePath, dropped)
		}
	}
	req := withStagedOverwrite(transfer.Request{
		Context:        ctx,
		Source:         sourceClient,
		Target:         targetClient,
		SourceProvider: mig.SourceProvider,
		TargetProvider: mig.TargetProvider,
		ResourceType:   task.ResourceType,
		SourcePath:     task.FilePath,
		UploadOptions:  storage.UploadOptions{Metadata: transferMeta, Overwrite: mig.ConflictStrategy == "OVERWRITE"},
		FileSize:       task.FileSize,
		SourceHash:     task.SourceHash.String,
		Throttler:      migrationThrottler,
		Progress:       progressChan,
		Metadata:       &migrationMetadataPolicy,
	}, targetClient, targetPath, task.ID, deleteAfterUpload)
	result, err := transfer.Run(req)
	if err != nil {
		if errors.Is(err, storage.ErrNativeDuplicate) {
			return p.skipMigrationTask(ctx, task, "Asset already exists in Immich; duplicate handled natively (SKIP)")
		}
		if errors.Is(err, storage.ErrDuplicateUID) || isWebDAVSystemConflict(err) {
			return p.skipMigrationTask(ctx, task, fmt.Sprintf("Sabredav/WebDAV target entry skipped (system conflict/forbidden): %v", err))
		}
		return err
	}
	if storage.TargetVerifiesByResourceID(mig.TargetProvider) {
		if result.UploadReceipt.TargetResourceID == "" {
			return fmt.Errorf("%s upload completed without target asset ID", mig.TargetProvider)
		}
		storage.SetImmichTargetAssetID(&transferMeta, result.UploadReceipt.TargetResourceID)
		metadata, err := json.Marshal(transferMeta)
		if err != nil {
			return fmt.Errorf("marshal %s target asset metadata: %w", mig.TargetProvider, err)
		}
		task.Metadata = metadata
		if err := p.tasks.UpdateClaimedTaskMetadata(ctx, task.Lease(), task.Metadata); err != nil {
			return fmt.Errorf("persist %s target asset ID: %w", mig.TargetProvider, markDatabaseError(err))
		}
	}

	logNonFatalMetadataError(task.ID, mig.TargetProvider, result.MetadataErr)
	if len(result.ConversionWarnings) > 0 {
		processorLogf("[Worker %s] [CONVERSION_DROPPED] migration %s task %s (%s %s): dropped unmappable properties: %s\n",
			p.workerID, mig.ID, task.ID, task.ResourceType, task.FilePath, strings.Join(result.ConversionWarnings, "; "))
	}

	// File-manager moves reuse the transfer pipeline but must never remove the
	// source until the destination stream has completed successfully. Directory
	// entries are intentionally not removed here: their content may still be
	// queued and an empty directory is safer than a partially removed tree.
	if moveDeleter != nil {
		if err := moveDeleter.DeleteFile(ctx, task.ResourceType, task.FilePath); err != nil {
			return fmt.Errorf("delete source after file-manager move: %w", err)
		}
	}

	// 5. Stream Hash Registration & Fast Task Completion
	// Network hash-verification queries against the target provider are omitted during
	// the transfer phase for maximum speed. Full checksum verification is performed
	// post-transfer by the Verifier daemon.
	if task.ResourceType == "files" {
		workerHash := result.WorkerHash()
		task.WorkerHash = sql.NullString{String: workerHash, Valid: true}
		task.TargetHash = sql.NullString{String: workerHash, Valid: true}

		if task.IsDirectory() {
			task.ChecksumVerified = true
		} else if targetClient.VerificationMode() == storage.VerificationSizeOnly {
			// Existence and size were already verified by transfer.Run immediately after upload.
			task.ChecksumVerified = true
		} else if targetClient.VerificationMode() == storage.VerificationCryptographicHash {
			// Fast inline verification using the existing connected targetClient
			tryInlineHashVerify(ctx, task, targetClient, task.ResourceType, targetPath, result.UploadReceipt.TargetResourceID)
		}
	} else {
		task.WorkerHash = sql.NullString{String: "DYNAMIC", Valid: true}
		task.TargetHash = sql.NullString{String: "DYNAMIC", Valid: true}
		task.ChecksumVerified = true
	}

	if err := held.Settle(); err != nil {
		return err
	}
	return p.completeMigrationTask(ctx, mig, task)
}
