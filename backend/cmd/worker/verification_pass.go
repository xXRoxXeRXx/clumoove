package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"backend/internal/claim"
	"backend/internal/db"
	"backend/internal/processor"
	"backend/internal/providerconn"
	"backend/internal/sanitize"
	"backend/internal/storage"
)

const (
	// verificationLease matches the lease that the verification claims grant.
	verificationLease   = 2 * time.Minute
	verificationRenewal = 15 * time.Second
)

type verificationPassConfig struct {
	GuardAlreadyHeld  bool
	EntityType        string
	EntityID          string
	UserID            string
	SourceProvider    string
	TargetProvider    string
	TargetURL         string
	TargetUsername    string
	TargetPassword    string
	TargetSpec        *providerconn.Spec
	TargetDir         string
	Threads           int
	TargetClient      verificationTarget
	NewTargetProvider func(ctx context.Context, providerType, urlStr, username, password string) (connectableVerificationTarget, error)
	GetTasks          func(ctx context.Context) ([]*db.Task, error)
	ReconcileProgress func() error
	MarkVerified      func(ctx context.Context, task *db.Task, targetHash string) (bool, error)
	MarkMismatch      func(ctx context.Context, task *db.Task) (bool, error)
	Release           func(ctx context.Context)
	RenewLease        func(ctx context.Context) (bool, error)
}

type verificationTarget interface {
	storage.FileExister
	storage.FileHasher
	VerificationMode() storage.VerificationMode
}

type connectableVerificationTarget interface {
	verificationTarget
	Connect(ctx context.Context) (bool, error)
	Close() error
}

func (v *checksumVerifier) runPass(ctx context.Context, cfg verificationPassConfig) {
	guardKey := verificationGuardKey(cfg.EntityType, cfg.EntityID)
	if !cfg.GuardAlreadyHeld {
		if _, loaded := v.verifyingEntities.LoadOrStore(guardKey, true); loaded {
			workerLogf("verifier", "[VERIFIER] Verification pass already in progress for %s %s, skipping tick.\n", cfg.EntityType, cfg.EntityID)
			return
		}
		defer v.verifyingEntities.Delete(guardKey)
	}
	if cfg.Release != nil {
		defer func() {
			releaseCtx, cancelRelease := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancelRelease()
			cfg.Release(releaseCtx)
		}()
	}

	passCtx, cancelPass := context.WithCancel(ctx)
	defer cancelPass()
	if cfg.RenewLease != nil {
		stillVerifying, err := cfg.RenewLease(passCtx)
		if err != nil {
			workerLogf("verifier", "[VERIFIER] Cannot confirm verification state for %s %s: %v\n", cfg.EntityType, cfg.EntityID, err)
			return
		}
		if !stillVerifying {
			return
		}
		held := claim.Hold(passCtx, claim.Config{
			Lease:    verificationLease,
			Interval: verificationRenewal,
			Renew:    cfg.RenewLease,
			OnError: func(err error) {
				workerLogf("verifier", "[VERIFIER] Cannot refresh verification state for %s %s: %v\n", cfg.EntityType, cfg.EntityID, err)
			},
		})
		defer held.Release()
		passCtx = held.Context()
	}

	canWrite := func() bool {
		return passCtx.Err() == nil
	}
	markVerified := func(task *db.Task, targetHash string) bool {
		if !canWrite() {
			return false
		}
		if cfg.MarkVerified != nil {
			ok, err := cfg.MarkVerified(passCtx, task, targetHash)
			if err != nil {
				workerLogf("verifier", "[VERIFIER] Failed to save verification for task %s: %v\n", task.ID, err)
			}
			return ok && err == nil
		}
		return v.tasks.MarkTaskChecksumVerified(passCtx, task.ID, targetHash) == nil
	}
	markMismatch := func(task *db.Task, message, targetHash string) {
		task.Status = "FAILED"
		task.ErrorMessage = sql.NullString{String: message, Valid: true}
		if targetHash != "" {
			task.TargetHash = sql.NullString{String: targetHash, Valid: true}
		}
		if !canWrite() {
			return
		}
		if cfg.MarkMismatch != nil {
			task.NextRetryAt = sql.NullTime{}
			_, _ = cfg.MarkMismatch(passCtx, task)
			return
		}
		task.NextRetryAt = sql.NullTime{Time: time.Now(), Valid: true}
		_ = v.tasks.UpdateTaskStatus(task)
	}

	unverifiedTasks, err := cfg.GetTasks(passCtx)
	if err != nil {
		workerLogf("verifier", "[VERIFIER] Error getting unverified tasks for %s %s: %v\n", cfg.EntityType, cfg.EntityID, err)
		return
	}

	total := len(unverifiedTasks)
	if total == 0 {
		_ = cfg.ReconcileProgress()
		workerLogf("verifier", "[VERIFIER] %s %s verification completed (0 unverified remaining).\n", cfg.EntityType, cfg.EntityID)
		return
	}

	if cfg.TargetProvider == "webdav" {
		workerLogf("verifier", "[VERIFIER] WebDAV target has no checksum API; validating each target size.\n")
	}

	passCtx = storage.WithLocalUserScope(passCtx, cfg.UserID)
	targetClient := cfg.TargetClient
	if targetClient == nil {
		createdTarget, ok := v.connectTarget(passCtx, cfg)
		if !ok {
			return
		}
		defer createdTarget.Close()
		targetClient = createdTarget
	}

	verificationMode := targetClient.VerificationMode()
	numWorkers := 1
	if verificationMode == storage.VerificationCryptographicHash {
		numWorkers = cfg.Threads
		if numWorkers <= 0 {
			numWorkers = 4
		}
		if numWorkers > 8 {
			numWorkers = 8
		}
		if numWorkers > total {
			numWorkers = total
		}
	}

	workerLogf("verifier", "[VERIFIER] Starting checksum verification pass for %d tasks in %s %s (%d workers)\n", total, cfg.EntityType, cfg.EntityID, numWorkers)

	taskChan := make(chan *db.Task, total)
	for _, t := range unverifiedTasks {
		taskChan <- t
	}
	close(taskChan)

	var (
		processedCount atomic.Int64
		wg             sync.WaitGroup
	)
	for i := 0; i < numWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range taskChan {
				if passCtx.Err() != nil {
					return
				}
				if !v.verifyTask(passCtx, cfg, targetClient, verificationMode, task, markVerified, markMismatch) {
					return
				}
				current := processedCount.Add(1)
				if current == 1 || current%50 == 0 || current == int64(total) {
					workerLogf("verifier", "[VERIFIER] %s %s verification progress: %d/%d tasks processed (%.1f%%)\n",
						cfg.EntityType, cfg.EntityID, current, total, float64(current)/float64(total)*100.0)
				}
			}
		}()
	}

	wg.Wait()
	if passCtx.Err() != nil {
		workerLogf("verifier", "[VERIFIER] %s %s verification pass aborted: %v\n", cfg.EntityType, cfg.EntityID, context.Cause(passCtx))
		return
	}
	_ = cfg.ReconcileProgress()
	workerLogf("verifier", "[VERIFIER] %s %s checksum verification pass completed.\n", cfg.EntityType, cfg.EntityID)
}

func (v *checksumVerifier) connectTarget(passCtx context.Context, cfg verificationPassConfig) (connectableVerificationTarget, bool) {
	spec := providerconn.Spec{
		Provider:          cfg.TargetProvider,
		URL:               cfg.TargetURL,
		Username:          cfg.TargetUsername,
		PlaintextPassword: cfg.TargetPassword,
	}
	if cfg.TargetSpec != nil {
		spec = *cfg.TargetSpec
	}
	var factory providerconn.TypedProviderFactory[connectableVerificationTarget]
	if cfg.NewTargetProvider != nil {
		factory = func(ctx context.Context, providerType, urlStr, username, password string, _ ...storage.ProviderOption) (connectableVerificationTarget, error) {
			return cfg.NewTargetProvider(ctx, providerType, urlStr, username, password)
		}
	}
	conn := providerconn.New(v.secretKey, nil)
	createdTarget, err := providerconn.OpenWith[connectableVerificationTarget](passCtx, conn, spec, factory)
	if err != nil {
		workerLogf("verifier", "[VERIFIER] Failed to create target provider for verification on %s %s: %v\n", cfg.EntityType, cfg.EntityID, err)
		return nil, false
	}
	connected, connectErr := createdTarget.Connect(passCtx)
	if !connected {
		_ = createdTarget.Close()
		if connectErr == nil {
			connectErr = errors.New("provider rejected connection")
		}
		workerLogf("verifier", "[VERIFIER] Failed to connect to target provider for verification on %s %s: %v\n", cfg.EntityType, cfg.EntityID, connectErr)
		return nil, false
	}
	return createdTarget, true
}

func (v *checksumVerifier) verifyTask(
	passCtx context.Context,
	cfg verificationPassConfig,
	targetClient verificationTarget,
	verificationMode storage.VerificationMode,
	task *db.Task,
	markVerified func(*db.Task, string) bool,
	markMismatch func(*db.Task, string, string),
) bool {
	isMailExport := task.ResourceType == "mails" && storage.ProviderSupportsMailExportTarget(cfg.TargetProvider)
	if (task.ResourceType != "files" && !isMailExport) || task.IsDirectory() {
		return markVerified(task, "")
	}

	verifyResourceType := task.ResourceType
	if isMailExport {
		verifyResourceType = "files"
	}

	targetPath := processor.EffectiveTargetPath(task, cfg.TargetDir, cfg.SourceProvider, cfg.TargetProvider)
	logTarget := targetPath
	if isMailExport {
		logTarget = "mail-export:" + task.ID
	}
	targetResourceID := ""
	verifiesByResourceID := storage.TargetVerifiesByResourceID(cfg.TargetProvider)
	if verifiesByResourceID {
		var metadata storage.FileMetadata
		if err := json.Unmarshal(task.Metadata, &metadata); err != nil {
			workerLogf("verifier", "[VERIFIER] Target-ID task %s has invalid metadata; leaving it unverified: %v\n", task.ID, err)
			return true
		}
		assetID := metadata.CustomProps["immich_target_asset_id"]
		if strings.TrimSpace(assetID) == "" {
			workerLogf("verifier", "[VERIFIER] Target-ID task %s has no persisted target asset ID; leaving it unverified until retransfer.\n", task.ID)
			return true
		}
		targetResourceID = assetID
	}

	var targetHash string
	var errHash error
	isDirErr := func(err error) bool {
		if err == nil {
			return false
		}
		msg := strings.ToLower(err.Error())
		return strings.Contains(msg, "is a directory") || strings.Contains(msg, "is a folder")
	}
	rewritten := storage.TargetRewritesContent(cfg.TargetProvider, targetPath)
	verifySizeAndMark := func(hash string, logSizeOnlyFallback bool) bool {
		if isDirErr(errHash) {
			workerLogf("verifier", "[VERIFIER] [DIRECTORY_VERIFIED] %s — target directory confirmed [PASSED]\n", logTarget)
			return markVerified(task, hash)
		}
		exists, targetSize, sizeErr := storage.VerifyTargetSizeByResourceID(passCtx, targetClient, verifyResourceType, targetPath, targetResourceID)
		if sizeErr != nil {
			if isDirErr(sizeErr) {
				workerLogf("verifier", "[VERIFIER] [DIRECTORY_VERIFIED] %s — target directory confirmed [PASSED]\n", logTarget)
				return markVerified(task, hash)
			}
			workerLogf("verifier", "[VERIFIER] Cannot recheck target size for %s: %v\n", logTarget, sizeErr)
			return false
		}
		if !exists || (!storage.TargetSizeMatches(cfg.TargetProvider, targetPath, targetSize, task.FileSize) && !(task.FileSize == 0 && task.IsDirectory())) {
			workerLogf("verifier", "[VERIFIER] [SIZE_MISMATCH] %s | Got: %d | Expected: %d\n", logTarget, targetSize, task.FileSize)
			markMismatch(task, fmt.Sprintf("target size mismatch: got %d bytes, expected %d", targetSize, task.FileSize), hash)
			return true
		}
		if !markVerified(task, hash) {
			return false
		}
		if logSizeOnlyFallback && rewritten && targetSize != task.FileSize {
			workerLogf("verifier", "[VERIFIER] [TARGET_REWRITES_CONTENT] %s %s: %s verified by existence only (%d bytes on target, %d bytes on source)\n",
				cfg.EntityType, cfg.EntityID, logTarget, targetSize, task.FileSize)
		} else if logSizeOnlyFallback {
			workerLogf("verifier", "[VERIFIER] [SIZE_ONLY_FALLBACK] %s %s: %s verified by size only (%d bytes)\n",
				cfg.EntityType, cfg.EntityID, logTarget, task.FileSize)
		}
		return true
	}

	if verificationMode == storage.VerificationSizeOnly {
		workerLogf("verifier", "[VERIFIER] [SIZE_ONLY] %s | Target does not expose a comparable cryptographic hash — verifying size (%d bytes)\n", logTarget, task.FileSize)
		return verifySizeAndMark("", false)
	}
	if verificationMode == storage.VerificationNone {
		workerLogf("verifier", "[VERIFIER] [NO_INDEPENDENT_VERIFICATION] %s | Target does not support verification\n", logTarget)
		return true
	}

	for attempt := 0; attempt < 3; attempt++ {
		hashCtx, taskCancel := context.WithTimeout(passCtx, 15*time.Second)
		targetHash, errHash = storage.GetFileHashByResourceID(hashCtx, targetClient, verifyResourceType, targetPath, targetResourceID)
		taskCancel()

		if (errHash == nil && targetHash != "") || isNonRetryableHashError(errHash) ||
			(verifiesByResourceID && errors.Is(errHash, storage.ErrNotFound)) {
			break
		}
		if attempt < 2 {
			select {
			case <-passCtx.Done():
				return false
			case <-time.After(2 * time.Second):
			}
		}
	}

	if errHash == nil && targetHash != "" {
		cmp := storage.CompareTargetHash(task.SourceHash.String, task.WorkerHash.String, targetHash)
		if cmp.HasSource {
			if cmp.Comparable {
				if cmp.Matched {
					workerLogf("verifier", "[VERIFIER] [MATCH] %s | Algo: %s | Hash: %s\n", logTarget, cmp.TargetAlgo, cmp.TargetValue)
					_ = markVerified(task, targetHash)
				} else if rewritten {
					workerLogf("verifier", "[VERIFIER] [TARGET_REWRITES_CONTENT] %s | The target provider changes this file type after upload — hash not comparable, checking existence only\n", logTarget)
					_ = verifySizeAndMark(targetHash, false)
				} else {
					workerLogf("verifier", "[VERIFIER] [MISMATCH] %s | Expected (%s): %s | Received (%s): %s — marking FAILED for automatic re-copy\n",
						logTarget, cmp.SourceAlgo, cmp.SourceValue, cmp.TargetAlgo, cmp.TargetValue)
					markMismatch(task, fmt.Sprintf("checksum mismatch: expected (%s) %s, got (%s) %s", cmp.SourceAlgo, cmp.SourceValue, cmp.TargetAlgo, cmp.TargetValue), targetHash)
				}
			} else if cmp.SourceAlgo == "ETAG" || cmp.TargetAlgo == "ETAG" {
				workerLogf("verifier", "[VERIFIER] [SIZE_VERIFIED] %s | Source (%s): %s | Target: No cryptographic hash on target (returned ETag: %s) — size (%d bytes) verified [PASSED]\n",
					logTarget, cmp.SourceAlgo, cmp.SourceValue, cmp.TargetValue, task.FileSize)
				_ = verifySizeAndMark(targetHash, false)
			} else {
				workerLogf("verifier", "[VERIFIER] [ALGO_DIFF] %s | Source (%s): %s | Target (%s): %s — size (%d bytes) verified\n",
					logTarget, cmp.SourceAlgo, cmp.SourceValue, cmp.TargetAlgo, cmp.TargetValue, task.FileSize)
				_ = verifySizeAndMark(targetHash, false)
			}
		} else {
			workerLogf("verifier", "[VERIFIER] [NO_SOURCE_HASH] %s | Target (%s): %s — registered target hash\n", logTarget, cmp.TargetAlgo, cmp.TargetValue)
			_ = verifySizeAndMark(targetHash, false)
		}
		return true
	}

	reason := "checksum not available"
	if errHash != nil {
		reason = sanitize.SanitizeError(errHash.Error())
	}
	if srcHash := storage.BestSourceHash(task.SourceHash.String, task.WorkerHash.String); srcHash != "" {
		workerLogf("verifier", "[VERIFIER] [NO_TARGET_HASH] %s | Expected: %s | Reason: %s — falling back to size verification (%d bytes)\n",
			logTarget, srcHash, reason, task.FileSize)
	} else {
		workerLogf("verifier", "[VERIFIER] [NO_TARGET_HASH] %s | Reason: %s — falling back to size verification (%d bytes)\n",
			logTarget, reason, task.FileSize)
	}
	return verifySizeAndMark("", true)
}

func isNonRetryableHashError(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, storage.ErrHashNotSupported) || errors.Is(err, storage.ErrChecksumNotAvailable) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "checksum not available") ||
		strings.Contains(msg, "not supported") ||
		strings.Contains(msg, "not implemented") ||
		strings.Contains(msg, "is a directory") ||
		strings.Contains(msg, "is a folder")
}
