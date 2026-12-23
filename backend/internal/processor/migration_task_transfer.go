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
	"backend/internal/sanitize"
	"backend/internal/storage"
	"backend/internal/throttle"
)

type inspectingTransferSource interface {
	InspectResource(ctx context.Context, resourceType, path string) (storage.CloudResource, error)
	transferSource
}

type migrationTarget interface {
	syncDirCreator
	syncTransferTarget
}

// executeMigrationTransfer owns the destination preparation, provider transfer,
// integrity bookkeeping for one claimed task. Terminal persistence belongs to
// the outcome stage.
func (p *Processor) executeMigrationTransfer(ctx context.Context, cancel context.CancelFunc, mig *db.Migration, task *db.Task, sourceClient inspectingTransferSource, targetClient migrationTarget, migrationThrottler *throttle.MigrationThrottler) error {
	// Update task status to RUNNING in DB.
	task.Status = "RUNNING"
	if err := p.tasks.UpdateClaimedTaskStatus(ctx, task); err != nil {
		processorLogf("[Worker %s] Failed to mark task %s RUNNING: %v", p.workerID, task.ID, err)
		return fmt.Errorf("failed to mark task running: %w", err)
	}

	var moveDeleter fileDeleter
	if fileManagerTransferOperation(mig.PickerSessionID) == "move" && task.ResourceType == "files" {
		deleter, ok := sourceClient.(fileDeleter)
		if !ok {
			return fmt.Errorf("%w: source provider does not support deleting files after move", storage.ErrPermanentTransfer)
		}
		moveDeleter = deleter
	}

	// Skip read-only system or app-generated calendar/contact collections
	if task.ResourceType != "files" && storage.IsSystemOrAppGeneratedPath(task.FilePath) {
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
		if task.ResourceType == "files" {
			targetPath = ResolveTargetPath(task.ResourceType, task.FilePath, task.Metadata, mig.TargetDir, mig.SourceProvider, mig.TargetProvider)

			if reason, reserved := storage.ReservedTargetPath(mig.TargetProvider, targetPath, true); reserved {
				return p.skipMigrationDirectoryTask(ctx, task, "Reserved on the target: "+reason)
			}

			// Check for case collisions on case-insensitive providers
			if sanitize.IsCaseInsensitive(mig.TargetProvider) {
				dirPath := path.Dir(targetPath)
				dirName := path.Base(targetPath)
				if collision, _ := sanitize.CheckCaseCollision(ctx, targetClient, task.ResourceType, dirPath, dirName); collision != "" {
					processorLogf("[Worker] Directory case collision detected: %s conflicts with %s", targetPath, collision)
					return p.skipMigrationDirectoryTask(ctx, task, fmt.Sprintf("Directory skipped due to case collision with %s", collision))
				}
			}
		}
		if err := targetClient.CreateDirectory(ctx, task.ResourceType, targetPath); err != nil {
			return fmt.Errorf("failed to create directory %s on target: %w", targetPath, err)
		}
		return p.completeMigrationDirectoryTask(ctx, mig, task)
	}

	// 3. Conflict Resolution
	var deleteAfterUpload bool // set true by OVERWRITE: delete original only after upload succeeds
	targetPath := task.FilePath
	targetPathPersisted := task.ResolvedTargetPath != ""
	if task.ResourceType == "files" && targetPathPersisted {
		targetPath = task.ResolvedTargetPath
	} else if task.ResourceType == "files" {
		targetPath = EffectiveTargetPath(task, mig.TargetDir, mig.SourceProvider, mig.TargetProvider)
	}

	// Synchronize parallel worker threads operating on the exact same target path
	unlockTarget := p.lockTargetFile(targetPath)
	defer unlockTarget()

	// 3a. Filename Sanitization (before conflict resolution)
	if task.ResourceType == "files" && !targetPathPersisted && mig.TargetProvider != "immich" {
		result := sanitize.SanitizeFilename(path.Base(targetPath), mig.TargetProvider)
		if result.Changed {
			dir := path.Dir(targetPath)
			targetPath = path.Join(dir, result.SanitizedName)
			processorLogf("[SANITIZE] %s: \"%s\" → \"%s\" (%s)",
				task.ID, result.OriginalName, result.SanitizedName, strings.Join(result.Reasons, ", "))
		}

		if sanitize.IsCaseInsensitive(mig.TargetProvider) {
			collision, err := sanitize.CheckCaseCollision(ctx, targetClient, task.ResourceType,
				path.Dir(targetPath), path.Base(targetPath))
			if err != nil {
				processorLogf("Warning: case collision check failed: %v", err)
			} else if collision != "" {
				resolved, err := sanitize.ResolveCollision(ctx, targetClient, task.ResourceType,
					path.Dir(targetPath), path.Base(targetPath), mig.TargetProvider)
				if err != nil {
					return fmt.Errorf("failed to resolve case collision: %w", err)
				}
				targetPath = path.Join(path.Dir(targetPath), resolved)
				processorLogf("[COLLISION] %s: case collision with \"%s\" → \"%s\"",
					task.ID, collision, path.Base(targetPath))
			}
		}
	}

	if task.ResourceType == "files" {
		if reason, reserved := storage.ReservedTargetPath(mig.TargetProvider, targetPath, false); reserved {
			return p.skipMigrationTask(ctx, task, "Reserved on the target: "+reason)
		}
	}

	// Directory tasks are queued independently and can run after a file task.
	// Ensure the destination hierarchy here as well, so parallel scheduling
	// cannot make an upload fail merely because its parent has not been created.
	if task.ResourceType == "files" {
		if err := targetClient.CreateParentDirectories(ctx, task.ResourceType, targetPath); err != nil {
			return fmt.Errorf("failed to create target directories: %w", err)
		}
	}

	// The database and API allow only SKIP, OVERWRITE, and RENAME, but retain
	// this guard for legacy rows and direct database writes. Falling through to
	// an upload would overwrite an existing WebDAV target via PUT.
	if !db.ValidConflictStrategy(mig.ConflictStrategy) {
		return fmt.Errorf("invalid migration conflict strategy %q", mig.ConflictStrategy)
	}

	nativeDuplicates := storage.UsesNativeDuplicateDetection(targetClient)
	if targetPathPersisted {
		// A prior attempt selected this exact destination. Re-running conflict
		// resolution would turn a retry into another rename once the first
		// attempt has created the target.
	} else if nativeDuplicates {
		// Immich determines duplicates from its native asset identity/checksum;
		// filename preflight would be both inaccurate and unsafe.
	} else if task.ResourceType == "files" && mig.ConflictStrategy == "OVERWRITE" {
		// Optimization: for OVERWRITE on files, bypass the pre-flight FileExists
		// network query (PROPFIND/HEAD) since the file will be overwritten regardless.
		deleteAfterUpload = true
	} else {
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
			if task.ResourceType != "files" {
				err = targetClient.DeleteFile(ctx, task.ResourceType, targetPath)
				if err != nil {
					if isWebDAVSystemConflict(err) {
						return p.skipMigrationTask(ctx, task, fmt.Sprintf("Skipped calendar/contact entry: %v", err))
					}
					return fmt.Errorf("failed to delete existing calendar/contact entry for overwrite: %w", err)
				}
			} else {
				switch mig.ConflictStrategy {
				case "SKIP":
					// An existing target must never be overwritten under SKIP,
					// including after a create-only HiDrive POST reports a race.
					return p.skipMigrationTask(ctx, task, "File already exists in target (SKIP)")

				case "RENAME":
					// Generate new target name
					dir := path.Dir(targetPath)
					ext := path.Ext(targetPath)
					base := strings.TrimSuffix(path.Base(targetPath), ext)

					counter := 1
					for {
						candidatePath := path.Join(dir, fmt.Sprintf("%s_copy%d%s", base, counter, ext))
						candidateExists, _, err := targetClient.FileExists(ctx, task.ResourceType, candidatePath)
						if err != nil {
							if isWebDAVSystemConflict(err) {
								return p.skipMigrationTask(ctx, task, fmt.Sprintf("Target rename candidate check skipped (WebDAV system conflict): %v", err))
							}
							return fmt.Errorf("failed to check existence of rename candidate: %w", err)
						}
						if !candidateExists {
							targetPath = candidatePath
							break
						}
						counter++
						if counter > 100 {
							return fmt.Errorf("failed to rename target file after 100 attempts")
						}
					}
				}
			}
		}
	}

	if task.ResourceType == "files" && !targetPathPersisted {
		// Persist the fully resolved destination before any upload. file_path is
		// deliberately immutable: retries must continue to download it from the
		// source while reusing this chosen target, and deferred verification must
		// not apply TargetDir a second time.
		if err := p.tasks.UpdateClaimedTaskResolvedTargetPath(ctx, task.Lease(), targetPath); err != nil {
			return fmt.Errorf("persist resolved target path: %w", err)
		}
		task.ResolvedTargetPath = targetPath
	}

	// 4. Download and Upload stream. The provider-facing pipeline is isolated in
	// runTransferCore below; lifecycle, conflict handling, and persistence stay here.
	// Providers without atomic-rename support (e.g. S3, Immich) write the
	// file to its final name during upload (via withStagedOverwrite), so the
	// ".tmp" suffix is never applied or leaked into logs/task bookkeeping.
	progressChan, stopProgress := p.startMigrationProgressReporter(ctx, cancel, mig.ID, task.Lease())
	defer stopProgress()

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
	req := withStagedOverwrite(transferRequest{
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
	transfer, err := runTransferCore(req)
	if err != nil {
		if errors.Is(err, storage.ErrNativeDuplicate) {
			return p.skipMigrationTask(ctx, task, "Asset already exists in Immich; duplicate handled natively (SKIP)")
		}
		if errors.Is(err, storage.ErrDuplicateUID) || isWebDAVSystemConflict(err) {
			return p.skipMigrationTask(ctx, task, fmt.Sprintf("Sabredav/WebDAV target entry skipped (system conflict/forbidden): %v", err))
		}
		return err
	}
	if mig.TargetProvider == "immich" {
		if transfer.UploadReceipt.TargetResourceID == "" {
			return fmt.Errorf("immich upload completed without target asset ID")
		}
		storage.SetImmichTargetAssetID(&transferMeta, transfer.UploadReceipt.TargetResourceID)
		metadata, err := json.Marshal(transferMeta)
		if err != nil {
			return fmt.Errorf("marshal immich target asset metadata: %w", err)
		}
		task.Metadata = metadata
		if err := p.tasks.UpdateClaimedTaskMetadata(ctx, task.Lease(), task.Metadata); err != nil {
			return fmt.Errorf("persist immich target asset ID: %w", err)
		}
	}

	logNonFatalMetadataError(task.ID, mig.TargetProvider, transfer.MetadataErr)
	if len(transfer.ConversionWarnings) > 0 {
		processorLogf("[Worker %s] [CONVERSION_DROPPED] migration %s task %s (%s %s): dropped unmappable properties: %s\n",
			p.workerID, mig.ID, task.ID, task.ResourceType, task.FilePath, strings.Join(transfer.ConversionWarnings, "; "))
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
		workerHash := transfer.WorkerHash()
		task.WorkerHash = sql.NullString{String: workerHash, Valid: true}
		task.TargetHash = sql.NullString{String: workerHash, Valid: true}

		if task.IsDirectory() {
			task.ChecksumVerified = true
		} else if targetClient.VerificationMode() == storage.VerificationSizeOnly {
			// Existence and size were already verified by runTransferCore immediately after upload.
			task.ChecksumVerified = true
		} else if targetClient.VerificationMode() == storage.VerificationCryptographicHash {
			// Fast inline verification using the existing connected targetClient
			tryInlineHashVerify(ctx, task, targetClient, task.ResourceType, targetPath, transfer.UploadReceipt.TargetResourceID)
		}
	} else {
		task.WorkerHash = sql.NullString{String: "DYNAMIC", Valid: true}
		task.TargetHash = sql.NullString{String: "DYNAMIC", Valid: true}
		task.ChecksumVerified = true
	}

	return p.completeMigrationTask(ctx, mig, task)
}
