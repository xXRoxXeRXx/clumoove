package processor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"backend/internal/oauth"
	"backend/internal/providerconn"
	"backend/internal/queue"
)

func (p *Processor) processTask(ctx context.Context, payload *queue.Payload, threadID int, pool *providerPool) (err error) {
	// Shadow ctx with a cancelable one
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	p.activeTasks.Store(payload.TaskID, activeTaskInfo{
		migrationID: payload.MigrationID,
		cancel:      cancel,
	})
	defer func() {
		p.activeTasks.Delete(payload.TaskID)
	}()

	ctx, claim, handled, err := p.claimMigrationTask(ctx, payload)
	if err != nil {
		return err
	}
	if handled {
		return nil
	}
	mig := claim.migration
	task := claim.task
	migrationThrottler := claim.throttler
	logPath := task.FilePath
	if task.ResourceType == "files" {
		logPath = EffectiveTargetPath(task, mig.TargetDir, mig.SourceProvider, mig.TargetProvider)
	}

	processorLogf("[Worker %s] Thread %d -> Request: [%s] %s (%d bytes) [%s -> %s]\n",
		p.workerID, threadID, strings.ToUpper(task.ResourceType), logPath, task.FileSize, mig.SourceProvider, mig.TargetProvider)

	// For OAuth providers: if the token is expired or within 2 minutes of expiry,
	// refresh it now so this task does not hit a 401 and the pool fingerprint
	// reflects the rotated encrypted token.
	if _, err := p.tokenRefresher().EnsureFreshMigrationToken(ctx, mig, "source", ""); err != nil {
		return fmt.Errorf("failed to refresh source OAuth token: %w", err)
	}
	if _, err := p.tokenRefresher().EnsureFreshMigrationToken(ctx, mig, "target", ""); err != nil {
		return fmt.Errorf("failed to refresh target OAuth token: %w", err)
	}

	conn := providerconn.New(p.secretKey, nil)
	poolKey := migrationProviderPoolKey(mig.ID)
	var sourceRefresher func(ctx context.Context, force bool) (string, error)
	if oauth.UsesOAuth(mig.SourceProvider, mig.SourceURL) && mig.SourceRefreshTokenEncrypted.Valid && mig.SourceRefreshTokenEncrypted.String != "" {
		sourceRefresher = func(refreshCtx context.Context, force bool) (string, error) {
			return p.tokenRefresher().SessionMigrationToken(refreshCtx, mig, "source", force)
		}
	}
	sourceClient, err := acquirePoolRole[inspectingTransferSource](pool, ctx, poolKey, "source", providerPoolSpec{
		providerType: mig.SourceProvider, url: mig.SourceURL, username: mig.SourceUsername,
		passwordEncrypted:      mig.SourcePasswordEncrypted,
		megaSessionIDEncrypted: mig.SourceMegaSessionIDEncrypted, megaMasterKeyEncrypted: mig.SourceMegaMasterKeyEncrypted,
		threads:               mig.Threads,
		connector:             conn,
		sessionTokenRefresher: sourceRefresher,
	})
	if err != nil {
		return formatPoolConnectError("source", err)
	}
	// MEGA's remote tree permits duplicate same-name folders. Serialize the
	// complete target operation before acquiring its client, so each client sees
	// the preceding task's tree and cannot race its parent-directory creation.
	unlockMegaTarget := p.lockMegaTarget(mig.TargetProvider, mig.TargetURL, mig.TargetUsername)
	defer unlockMegaTarget()
	var targetRefresher func(ctx context.Context, force bool) (string, error)
	if oauth.UsesOAuth(mig.TargetProvider, mig.TargetURL) && mig.TargetRefreshTokenEncrypted.Valid && mig.TargetRefreshTokenEncrypted.String != "" {
		targetRefresher = func(refreshCtx context.Context, force bool) (string, error) {
			return p.tokenRefresher().SessionMigrationToken(refreshCtx, mig, "target", force)
		}
	}
	targetClient, err := acquirePoolRole[migrationTarget](pool, ctx, poolKey, "target", providerPoolSpec{
		providerType: mig.TargetProvider, url: mig.TargetURL, username: mig.TargetUsername,
		passwordEncrypted:      mig.TargetPasswordEncrypted,
		megaSessionIDEncrypted: mig.TargetMegaSessionIDEncrypted, megaMasterKeyEncrypted: mig.TargetMegaMasterKeyEncrypted,
		threads:               mig.Threads,
		connector:             conn,
		sessionTokenRefresher: targetRefresher,
	})
	if err != nil {
		return formatPoolConnectError("target", err)
	}

	return p.executeMigrationTransfer(ctx, mig, task, sourceClient, targetClient, migrationThrottler)
}

func formatPoolConnectError(role string, err error) error {
	switch {
	case errors.Is(err, providerconn.ErrDecryptCredential):
		return fmt.Errorf("failed to decrypt %s password: %w", role, err)
	case errors.Is(err, providerconn.ErrDecodeMegaSession):
		return fmt.Errorf("failed to decrypt %s MEGA session: %w", role, err)
	default:
		return fmt.Errorf("failed to connect to %s provider: %w", role, err)
	}
}
