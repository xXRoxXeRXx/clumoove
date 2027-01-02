package oauth

import (
	"context"
	"errors"
	"fmt"

	"backend/internal/crypto"
	"backend/internal/db"
)

// JobMigrationStore is the narrow migration persistence seam required by
// Refresher's migration token lifecycle methods.
type JobMigrationStore interface {
	GetMigrationContext(ctx context.Context, id string) (*db.Migration, error)
	TokenSink(migrationID, role string) db.OAuthReauthSink
}

// JobSyncStore is the narrow sync-job persistence seam required by Refresher's
// sync-job token lifecycle methods.
type JobSyncStore interface {
	GetSyncJobContext(ctx context.Context, id string) (*db.SyncJob, error)
	SyncJobTokenSink(syncJobID, role string) db.OAuthReauthSink
}

// EnsureFreshMigrationToken returns a usable access token for one side of a
// migration and updates mig to the stored credentials. It returns access if no
// refresh is due or the migration has no refresh token.
func (r *Refresher) EnsureFreshMigrationToken(ctx context.Context, mig *db.Migration, role, access string) (string, error) {
	return r.freshMigrationToken(ctx, mig, role, access, false)
}

// ForceRefreshMigrationToken forces a refresh after an OAuth provider rejects
// the current migration access token.
func (r *Refresher) ForceRefreshMigrationToken(ctx context.Context, mig *db.Migration, role string) (string, error) {
	return r.freshMigrationToken(ctx, mig, role, "", true)
}

// PlainAccessToken returns the plaintext access token from fresh, decrypting
// fresh.Stored.Access when the token was unchanged.
func (r *Refresher) PlainAccessToken(fresh FreshToken) (string, error) {
	if fresh.AccessToken != "" {
		return fresh.AccessToken, nil
	}
	return crypto.DecryptWithDomain(fresh.Stored.Access, r.cfg.EncryptionKey, crypto.DomainOAuthAccessToken)
}

// SessionToken returns the callback with which a long-lived mail session gets a
// usable plaintext access token for owner. It reads the stored credential again
// on every call, so owner.Current is not needed.
func (r *Refresher) SessionToken(owner TokenOwner) func(ctx context.Context, force bool) (string, error) {
	return func(ctx context.Context, force bool) (string, error) {
		current, err := owner.Load(ctx)
		if err != nil {
			return "", err
		}
		owner := owner
		owner.Current = current
		fresh, err := r.EnsureFresh(ctx, owner, FreshOptions{Force: force})
		if err != nil {
			return "", fmt.Errorf("refresh OAuth token of %s: %w", owner.Label, err)
		}
		return r.PlainAccessToken(fresh)
	}
}

// SessionMigrationToken returns a usable plaintext access token for one side of
// a migration, forcing a refresh when force is true and decrypting the stored
// token when no refresh was required.
func (r *Refresher) SessionMigrationToken(ctx context.Context, mig *db.Migration, role string, force bool) (string, error) {
	tok, err := r.freshMigrationToken(ctx, mig, role, "", force)
	if err != nil {
		return "", err
	}
	if tok != "" {
		return tok, nil
	}
	return crypto.DecryptWithDomain(MigrationToken(mig, role).Access, r.cfg.EncryptionKey, crypto.DomainOAuthAccessToken)
}

// EnsureFreshSyncToken returns a usable access token for one side of a sync job
// and updates job to the stored credentials. It returns access if no refresh is
// due or the job has no refresh token.
func (r *Refresher) EnsureFreshSyncToken(ctx context.Context, job *db.SyncJob, role, access string) (string, error) {
	return r.freshSyncToken(ctx, job, role, access, false)
}

// ForceRefreshSyncToken forces a refresh after an OAuth provider rejects the
// current sync-job access token.
func (r *Refresher) ForceRefreshSyncToken(ctx context.Context, job *db.SyncJob, role string) (string, error) {
	return r.freshSyncToken(ctx, job, role, "", true)
}

func (r *Refresher) freshMigrationToken(ctx context.Context, mig *db.Migration, role, access string, force bool) (string, error) {
	provider := mig.TargetProvider
	if role == "source" {
		provider = mig.SourceProvider
	}
	fresh, err := r.EnsureFresh(ctx, TokenOwner{
		UserID:   mig.UserID.String,
		Provider: provider,
		Label:    fmt.Sprintf("migration %s %s", mig.ID, role),
		Current:  MigrationToken(mig, role),
		Load: func(loadCtx context.Context) (StoredToken, error) {
			latest, err := r.cfg.Migrations.GetMigrationContext(loadCtx, mig.ID)
			if err != nil {
				return StoredToken{}, err
			}
			setMigrationToken(mig, "source", MigrationToken(latest, "source"))
			setMigrationToken(mig, "target", MigrationToken(latest, "target"))
			mig.UpdatedAt = latest.UpdatedAt
			return MigrationToken(mig, role), nil
		},
		Sink: func() db.OAuthTokenSink { return r.cfg.Migrations.TokenSink(mig.ID, role) },
	}, FreshOptions{Force: force})
	if err != nil {
		return accessWithoutRefreshToken(role, access, force, err)
	}
	setMigrationToken(mig, role, fresh.Stored)
	return plainAccess(fresh, access), nil
}

func (r *Refresher) freshSyncToken(ctx context.Context, job *db.SyncJob, role, access string, force bool) (string, error) {
	provider := job.TargetProvider
	if role == "source" {
		provider = job.SourceProvider
	}
	fresh, err := r.EnsureFresh(ctx, TokenOwner{
		UserID:   job.UserID,
		Provider: provider,
		Label:    fmt.Sprintf("sync %s %s", job.ID, role),
		Current:  SyncJobToken(job, role),
		Load: func(loadCtx context.Context) (StoredToken, error) {
			latest, err := r.cfg.Syncs.GetSyncJobContext(loadCtx, job.ID)
			if err != nil {
				return StoredToken{}, err
			}
			setSyncJobToken(job, "source", SyncJobToken(latest, "source"))
			setSyncJobToken(job, "target", SyncJobToken(latest, "target"))
			job.UpdatedAt = latest.UpdatedAt
			return SyncJobToken(job, role), nil
		},
		Sink: func() db.OAuthTokenSink { return r.cfg.Syncs.SyncJobTokenSink(job.ID, role) },
	}, FreshOptions{Force: force})
	if err != nil {
		return accessWithoutRefreshToken(role, access, force, err)
	}
	setSyncJobToken(job, role, fresh.Stored)
	return plainAccess(fresh, access), nil
}

// accessWithoutRefreshToken lets a job that never had a refresh token try the
// access token it has. Every other failure is final.
func accessWithoutRefreshToken(role, access string, force bool, err error) (string, error) {
	if !force && errors.Is(err, ErrNoRefreshToken) {
		return access, nil
	}
	return "", fmt.Errorf("refresh OAuth token for %s: %w", role, err)
}

func plainAccess(fresh FreshToken, access string) string {
	if fresh.Outcome == TokenUnchanged {
		return access
	}
	return fresh.AccessToken
}

// MigrationToken returns the OAuth credential of one side of a migration.
func MigrationToken(mig *db.Migration, role string) StoredToken {
	if role == "source" {
		return StoredToken{mig.SourcePasswordEncrypted, mig.SourceRefreshTokenEncrypted, mig.SourceTokenExpiresAt}
	}
	return StoredToken{mig.TargetPasswordEncrypted, mig.TargetRefreshTokenEncrypted, mig.TargetTokenExpiresAt}
}

func setMigrationToken(mig *db.Migration, role string, token StoredToken) {
	if role == "source" {
		mig.SourcePasswordEncrypted, mig.SourceRefreshTokenEncrypted, mig.SourceTokenExpiresAt = token.Access, token.Refresh, token.ExpiresAt
	} else {
		mig.TargetPasswordEncrypted, mig.TargetRefreshTokenEncrypted, mig.TargetTokenExpiresAt = token.Access, token.Refresh, token.ExpiresAt
	}
}

// SyncJobToken returns the OAuth credential of one side of a sync job.
func SyncJobToken(job *db.SyncJob, role string) StoredToken {
	if role == "source" {
		return StoredToken{job.SourcePasswordEncrypted, job.SourceRefreshTokenEncrypted, job.SourceTokenExpiresAt}
	}
	return StoredToken{job.TargetPasswordEncrypted, job.TargetRefreshTokenEncrypted, job.TargetTokenExpiresAt}
}

func setSyncJobToken(job *db.SyncJob, role string, token StoredToken) {
	if role == "source" {
		job.SourcePasswordEncrypted, job.SourceRefreshTokenEncrypted, job.SourceTokenExpiresAt = token.Access, token.Refresh, token.ExpiresAt
	} else {
		job.TargetPasswordEncrypted, job.TargetRefreshTokenEncrypted, job.TargetTokenExpiresAt = token.Access, token.Refresh, token.ExpiresAt
	}
}
