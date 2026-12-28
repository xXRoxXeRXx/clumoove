package processor

import (
	"context"
	"strings"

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

// targetClaims locks the paths that conflict resolution selects instead of the
// planned one, so that no parallel task uploads to them. The planned path must
// already be locked by the caller.
//
// Further paths are only tried, never waited for: two tasks that each hold the
// path the other one wants would otherwise deadlock.
type targetClaims struct {
	proc         *Processor
	target       targetpath.ExistenceChecker
	provider     string
	resourceType string
	planned      string
	releases     []func()
}

func (c *targetClaims) Reserve(ctx context.Context, targetPath string) (bool, error) {
	if targetPath == c.planned {
		return true, nil
	}
	return c.Move(ctx, targetPath)
}

func (c *targetClaims) Move(ctx context.Context, targetPath string) (bool, error) {
	release, ok := c.proc.targetFileLocks.tryLock(targetLockKey(targetPath, c.provider))
	if !ok {
		return false, nil
	}
	// Another task may have finished its upload to this path between the
	// caller's existence check and the lock.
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
