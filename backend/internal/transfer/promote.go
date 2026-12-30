package transfer

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"backend/internal/observability"
	"backend/internal/storage"
)

const (
	// stagingCleanupTimeout bounds the removal of a staging file.
	stagingCleanupTimeout = 15 * time.Second
	// swapStepTimeout bounds each rename of a swap, because a cancellation does
	// not interrupt it.
	swapStepTimeout = 10 * time.Minute
)

// Promoter is what replacing a file through a staging file needs from a target.
type Promoter interface {
	storage.FileExister
	DeleteFile(ctx context.Context, resourceType, path string) error
	RenameFile(ctx context.Context, resourceType, oldPath, newPath string) error
}

// Promotion describes how a staged upload becomes the final file.
type Promotion struct {
	ResourceType string
	FinalPath    string
	UploadPath   string
	// BackupPath holds the previous file during the swap. It must stay the same
	// between attempts, so that the next one finds what an interrupted one left.
	BackupPath string
	// Replace allows replacing a file at FinalPath.
	Replace bool
}

// Guard ties staging to a claim that can be lost while the transfer runs.
type Guard struct {
	// Held ends with the claim, but not with a shutdown or a cancelled job. The
	// promotion and the cleanup run under it.
	Held context.Context
	// Renew confirms the claim. An error stops the promotion.
	Renew func() error
}

// WithStaging makes req upload to p.UploadPath and promote that file once it is
// complete. A failed upload removes the staging file, unless the claim of guard
// is lost. A nil guard uses the context of the request.
func WithStaging(req Request, target Promoter, p Promotion, guard *Guard) Request {
	p.ResourceType = req.ResourceType
	req.TargetPath = p.UploadPath
	req.VerificationPath = p.FinalPath
	req.AbortUpload = func(ctx context.Context) {
		if guard != nil {
			_ = guard.Renew()
			if ctx = guard.Held; ctx.Err() != nil {
				return // The staging file is left to the next claim.
			}
		}
		removeStaging(ctx, target, p)
	}
	req.Finalize = func(ctx context.Context) error {
		if guard != nil {
			ctx = guard.Held
			if err := guard.Renew(); err != nil {
				if ctx.Err() == nil {
					removeStaging(ctx, target, p)
				}
				return err
			}
		}
		if err := Promote(ctx, target, p); err != nil {
			return fmt.Errorf("failed to promote temporary upload to target path: %w", err)
		}
		return nil
	}
	return req
}

func removeStaging(ctx context.Context, target Promoter, p Promotion) {
	ctx, cancel := context.WithTimeout(ctx, stagingCleanupTimeout)
	defer cancel()
	if err := target.DeleteFile(ctx, p.ResourceType, p.UploadPath); err != nil {
		slog.WarnContext(ctx, "staging_cleanup_failed", slog.String("error_kind", observability.ErrorKind(err)))
		slog.DebugContext(ctx, "staging_cleanup_failed", observability.ErrorAttr(err, true))
	}
}

// RollbackError reports that a promotion failed and that the previous file could
// not be put back. That file still exists at PreservedPath.
type RollbackError struct {
	PreservedPath string
	Err           error // why the promotion failed
	RollbackErr   error
}

func (e *RollbackError) Error() string {
	return fmt.Sprintf("failed to promote temporary upload: %v; failed to restore preserved target from %q: %v", e.Err, e.PreservedPath, e.RollbackErr)
}

func (e *RollbackError) Unwrap() error { return e.Err }

// Promote moves the staged file to its final path. The previous file is moved to
// the backup path first and deleted only once the new one is in place. If the
// swap fails, the previous file is moved back. A backup that cannot be deleted
// is kept and reported, so that a transient error never turns into data loss.
//
// The end of ctx is respected before the swap and before the backup is deleted,
// but not in between: a swap that stops halfway would leave no file at the final
// path.
//
// The file manager has its own version in the storage package, which this package
// imports. It also differs on purpose: it answers a waiting user, so a kept
// backup is no failure there, and it uses renames that replace the target.
func Promote(ctx context.Context, target Promoter, p Promotion) error {
	replacing := false
	if p.Replace {
		var err error
		if replacing, _, err = target.FileExists(ctx, p.ResourceType, p.FinalPath); err != nil {
			return fmt.Errorf("failed to check target before overwrite promotion: %w", err)
		}
	}
	if replacing {
		backupExists, _, err := target.FileExists(ctx, p.ResourceType, p.BackupPath)
		if err != nil {
			return fmt.Errorf("failed to check overwrite backup path: %w", err)
		}
		if backupExists {
			// Left by an earlier attempt. The final path has a file, so the backup
			// is not needed anymore.
			if err := target.DeleteFile(ctx, p.ResourceType, p.BackupPath); err != nil {
				return fmt.Errorf("recovery backup already exists at %q and cleanup failed: %w", p.BackupPath, err)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	rename := func(from, to string) error {
		stepCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), swapStepTimeout)
		defer cancel()
		return target.RenameFile(stepCtx, p.ResourceType, from, to)
	}
	if replacing {
		if err := rename(p.FinalPath, p.BackupPath); err != nil {
			return fmt.Errorf("failed to preserve existing target before overwrite promotion: %w", err)
		}
	}
	if err := rename(p.UploadPath, p.FinalPath); err != nil {
		var rollbackErr error
		if replacing {
			rollbackErr = rename(p.BackupPath, p.FinalPath)
		}
		if ctx.Err() == nil {
			removeStaging(ctx, target, p)
		}
		switch {
		case rollbackErr != nil:
			return &RollbackError{PreservedPath: p.BackupPath, Err: err, RollbackErr: rollbackErr}
		case replacing:
			return fmt.Errorf("failed to promote temporary upload; preserved target restored: %w", err)
		default:
			return fmt.Errorf("failed to promote temporary upload: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if replacing {
		if err := target.DeleteFile(ctx, p.ResourceType, p.BackupPath); err != nil {
			return fmt.Errorf("overwrite promoted target but failed to remove preserved backup %q: %w", p.BackupPath, err)
		}
	}
	return nil
}
