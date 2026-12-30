package processor

import (
	"errors"
	"time"

	"backend/internal/storage"
	"backend/internal/transfer"
)

// failMetadataOnAuth fails a transfer only when the target rejected credentials.
func failMetadataOnAuth(err error) bool { return errors.Is(err, storage.ErrAuth) }

// Per-caller metadata policies. Migrations never fail a task over metadata and
// bound no call by time; sync bounds each call and fails only on ErrAuth.
// Restore reports every outcome as a typed warning and does not use these.
var (
	migrationMetadataPolicy = transfer.MetadataPolicy{}
	syncMetadataPolicy      = transfer.MetadataPolicy{Timeout: 15 * time.Second, FailOn: failMetadataOnAuth}
)

// logNonFatalMetadataError keeps a metadata failure that did not fail the
// transfer visible to operators. Platforms that cannot store the metadata are
// expected and stay quiet.
func logNonFatalMetadataError(taskID, targetProvider string, err error) {
	if err == nil || errors.Is(err, storage.ErrUnsupportedOnPlatform) {
		return
	}
	processorLogf("Warning: metadata propagation failed for task %s (target provider %s): %v", taskID, targetProvider, err)
}

type stagedOverwriteTarget interface {
	atomicRenameChecker
	transfer.Promoter
}

// withStagedOverwrite configures req to upload to a ".tmp" staging path and
// promote it to finalPath when replacingTarget is true and the target supports
// atomic rename. Otherwise it uploads to finalPath directly.
func withStagedOverwrite(req transfer.Request, target stagedOverwriteTarget, finalPath, taskID string, replacingTarget bool) transfer.Request {
	if !useTempThenRename(target, replacingTarget) {
		req.TargetPath = finalPath
		req.VerificationPath = finalPath
		return req
	}
	return transfer.WithStaging(req, target, transfer.Promotion{
		FinalPath:  finalPath,
		UploadPath: finalPath + ".tmp",
		BackupPath: overwriteBackupPath(finalPath, taskID),
		Replace:    true,
	}, nil)
}
