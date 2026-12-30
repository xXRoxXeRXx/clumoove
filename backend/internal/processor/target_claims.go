package processor

import (
	"context"
	"fmt"
	"strings"

	"backend/internal/db"
	"backend/internal/sanitize"
	"backend/internal/targetpath"
)

// targetLockKey returns the lock key of a target path. Paths that differ only
// in case are the same file on providers that ignore case.
func targetLockKey(targetPath, provider string) string {
	if sanitize.IsCaseInsensitive(provider) {
		return strings.ToLower(targetPath)
	}
	return targetPath
}

// targetClaims reserves target paths, so that no other task of the migration
// uploads to them. The database reservation holds across worker processes and
// until the task is deleted, so a task that waits for its retry keeps its path.
//
// The lock on top of it covers tasks of this process that do not reserve their
// planned path. The caller must already hold the lock of the planned path.
// Further paths are only tried, never waited for: two tasks that each hold the
// path the other one wants would otherwise deadlock.
type targetClaims struct {
	proc         *Processor
	target       targetpath.ExistenceChecker
	lease        db.Lease
	provider     string
	resourceType string
	planned      string
	// reservePlanned is set for RENAME only. With SKIP and OVERWRITE, tasks with
	// the same planned path must all get it to skip or replace the file there.
	reservePlanned bool
	releases       []func()
}

func (c *targetClaims) Reserve(ctx context.Context, targetPath string) (bool, error) {
	if targetPath != c.planned {
		return c.Move(ctx, targetPath)
	}
	if !c.reservePlanned {
		return true, nil
	}
	return c.reserve(ctx, targetPath)
}

func (c *targetClaims) reserve(ctx context.Context, targetPath string) (bool, error) {
	reserved, err := c.proc.tasks.ReserveClaimedTaskTargetPath(ctx, c.lease, targetLockKey(targetPath, c.provider))
	if err != nil {
		return false, fmt.Errorf("reserve target path: %w", markDatabaseError(err))
	}
	return reserved, nil
}

func (c *targetClaims) Move(ctx context.Context, targetPath string) (bool, error) {
	release, ok := c.proc.targetFileLocks.tryLock(targetLockKey(targetPath, c.provider))
	if !ok {
		return false, nil
	}
	reserved, err := c.reserve(ctx, targetPath)
	if err != nil || !reserved {
		release()
		return false, err
	}
	// Another task may have finished its upload to this path between the
	// caller's existence check and the reservation.
	exists, _, err := c.target.FileExists(ctx, c.resourceType, targetPath)
	if err != nil || exists {
		release()
		return false, err
	}
	c.releases = append(c.releases, release)
	return true, nil
}

func (c *targetClaims) release() {
	for _, release := range c.releases {
		release()
	}
	c.releases = nil
}
