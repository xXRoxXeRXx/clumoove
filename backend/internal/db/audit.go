package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"time"
)

type AuditAction string

const (
	AuditLoginSuccess             AuditAction = "LOGIN_SUCCESS"
	AuditLoginFailed              AuditAction = "LOGIN_FAILED"
	AuditSessionRevoked           AuditAction = "SESSION_REVOKED"
	AuditRegistration             AuditAction = "REGISTRATION"
	AuditUserCreated              AuditAction = "USER_CREATED"
	AuditProfileCreated           AuditAction = "PROFILE_CREATED"
	AuditProfileUpdated           AuditAction = "PROFILE_UPDATED"
	AuditProfileDeleted           AuditAction = "PROFILE_DELETED"
	AuditMigrationCreated         AuditAction = "MIGRATION_CREATED"
	AuditMigrationStarted         AuditAction = "MIGRATION_STARTED"
	AuditMigrationCompleted       AuditAction = "MIGRATION_COMPLETED"
	AuditMigrationFailed          AuditAction = "MIGRATION_FAILED"
	AuditMigrationPaused          AuditAction = "MIGRATION_PAUSED"
	AuditMigrationResumed         AuditAction = "MIGRATION_RESUMED"
	AuditMigrationCancelled       AuditAction = "MIGRATION_CANCELLED"
	AuditMigrationDeleted         AuditAction = "MIGRATION_DELETED"
	AuditMigrationRecovered       AuditAction = "MIGRATION_RECOVERED"
	AuditSettingUpdated           AuditAction = "SETTING_UPDATED"
	AuditUserSuspended            AuditAction = "USER_SUSPENDED"
	AuditUserReactivated          AuditAction = "USER_REACTIVATED"
	AuditUserDeleted              AuditAction = "USER_DELETED"
	AuditUserRoleChanged          AuditAction = "USER_ROLE_CHANGED"
	Audit2FAEnabled               AuditAction = "2FA_ENABLED"
	Audit2FADisabled              AuditAction = "2FA_DISABLED"
	Audit2FAVerified              AuditAction = "2FA_VERIFIED"
	Audit2FAFailed                AuditAction = "2FA_FAILED"
	AuditPasswordResetRequested   AuditAction = "PASSWORD_RESET_REQUESTED"
	AuditPasswordResetCompleted   AuditAction = "PASSWORD_RESET_COMPLETED"
	AuditEmailChangeRequested     AuditAction = "EMAIL_CHANGE_REQUESTED"
	AuditEmailChanged             AuditAction = "EMAIL_CHANGED"
	AuditSyncCreated              AuditAction = "SYNC_CREATED"
	AuditSyncStarted              AuditAction = "SYNC_STARTED"
	AuditSyncCompleted            AuditAction = "SYNC_COMPLETED"
	AuditSyncFailed               AuditAction = "SYNC_FAILED"
	AuditSyncPaused               AuditAction = "SYNC_PAUSED"
	AuditSyncResumed              AuditAction = "SYNC_RESUMED"
	AuditSyncDeleted              AuditAction = "SYNC_DELETED"
	AuditSyncRecovered            AuditAction = "SYNC_RECOVERED"
	AuditSyncUpdated              AuditAction = "SYNC_UPDATED"
	AuditBackupCreated            AuditAction = "BACKUP_CREATED"
	AuditBackupStarted            AuditAction = "BACKUP_STARTED"
	AuditBackupPaused             AuditAction = "BACKUP_PAUSED"
	AuditBackupResumed            AuditAction = "BACKUP_RESUMED"
	AuditBackupDeleted            AuditAction = "BACKUP_DELETED"
	AuditBackupPassphraseTested   AuditAction = "BACKUP_PASSPHRASE_TESTED"
	AuditBackupPassphraseChanged  AuditAction = "BACKUP_PASSPHRASE_CHANGED"
	AuditBackupPassphraseRejected AuditAction = "BACKUP_PASSPHRASE_REJECTED"
	AuditBackupCredentialsChanged AuditAction = "BACKUP_CREDENTIALS_CHANGED"
	AuditBackupImportStarted      AuditAction = "BACKUP_IMPORT_STARTED"
	AuditBackupImported           AuditAction = "BACKUP_IMPORTED"
	AuditRestorePreviewCreated    AuditAction = "RESTORE_PREVIEW_CREATED"
	AuditRestorePreviewReady      AuditAction = "RESTORE_PREVIEW_READY"
	AuditRestorePreviewFailed     AuditAction = "RESTORE_PREVIEW_FAILED"
	AuditRestorePreviewCancelled  AuditAction = "RESTORE_PREVIEW_CANCELLED"
	AuditRestorePreviewExpired    AuditAction = "RESTORE_PREVIEW_EXPIRED"
	AuditRestoreCreated           AuditAction = "RESTORE_CREATED"
	AuditRestoreStarted           AuditAction = "RESTORE_STARTED"
	AuditRestoreCompleted         AuditAction = "RESTORE_COMPLETED"
	AuditRestorePartial           AuditAction = "RESTORE_PARTIAL"
	AuditRestoreFailed            AuditAction = "RESTORE_FAILED"
	AuditRestoreCancelled         AuditAction = "RESTORE_CANCELLED"
	AuditRestoreDeleted           AuditAction = "RESTORE_DELETED"
	AuditRestoreRecovered         AuditAction = "RESTORE_RECOVERED"
	AuditRepositoryCheckCreated   AuditAction = "REPOSITORY_CHECK_CREATED"
	AuditRepositoryCheckCompleted AuditAction = "REPOSITORY_CHECK_COMPLETED"
	AuditRepositoryCheckFailed    AuditAction = "REPOSITORY_CHECK_FAILED"
	AuditRepositoryCheckCancelled AuditAction = "REPOSITORY_CHECK_CANCELLED"
	AuditRepositoryCheckRecovered AuditAction = "REPOSITORY_CHECK_RECOVERED"
	AuditRepositoryDamageDetected AuditAction = "REPOSITORY_DAMAGE_DETECTED"
	AuditFileUploadCompleted      AuditAction = "FILE_UPLOAD_COMPLETED"
	AuditFileDirectoryCreated     AuditAction = "FILE_DIRECTORY_CREATED"
	AuditFileItemDeleted          AuditAction = "FILE_ITEM_DELETED"
	AuditFileItemRenamed          AuditAction = "FILE_ITEM_RENAMED"
	AuditFileItemCopied           AuditAction = "FILE_ITEM_COPIED"
	AuditFileItemMoved            AuditAction = "FILE_ITEM_MOVED"
)

const (
	AuditBackupCompleted       AuditAction = "BACKUP_COMPLETED"
	AuditBackupPartial         AuditAction = "BACKUP_PARTIAL"
	AuditBackupFailed          AuditAction = "BACKUP_FAILED"
	AuditBackupSnapshotDamaged AuditAction = "BACKUP_SNAPSHOT_DAMAGED"
)

type AuditEntry struct {
	UserID  sql.NullString
	Action  AuditAction
	Target  string
	IP      string
	Details json.RawMessage
}

type AuditLogRow struct {
	ID        int64           `json:"id"`
	UserID    string          `json:"user_id"`
	Action    AuditAction     `json:"action"`
	Target    string          `json:"target"`
	IP        string          `json:"ip"`
	Details   json.RawMessage `json:"details"`
	CreatedAt time.Time       `json:"created_at"`
}

type AuditLogParams struct {
	Page   int
	Limit  int
	Action string
	UserID string
	Target string
	From   string
	To     string
}

// writeAuditLog queues a bounded best-effort insert so audit persistence never
// delays the request or background operation that produced the event.
func writeAuditLog(database *sql.DB, e AuditEntry) {
	writeAuditLogContext(context.Background(), database, e)
}

// writeAuditLogContext queues a bounded best-effort audit insert that is
// cancelled when the caller's operation has ended.
func writeAuditLogContext(ctx context.Context, database *sql.DB, e AuditEntry) {
	if database == nil {
		return
	}
	var details interface{}
	if len(e.Details) > 0 {
		details = e.Details
	}
	query := `
		INSERT INTO audit_log (user_id, action, target, ip, details)
		VALUES ($1, $2, $3, $4, $5)
	`
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if _, err := database.ExecContext(ctx, query, e.UserID, string(e.Action), e.Target, e.IP, details); err != nil {
			log.Printf("WARNING: failed to write audit log (action=%s target=%s): %v", e.Action, e.Target, err)
		}
	}()
}

func listAuditLog(database *sql.DB, p AuditLogParams) ([]AuditLogRow, int, error) {
	where := "TRUE"
	args := []interface{}{}
	idx := 1
	if p.Action != "" {
		where += fmt.Sprintf(" AND action = $%d", idx)
		args = append(args, p.Action)
		idx++
	}
	if p.UserID != "" {
		where += fmt.Sprintf(" AND user_id = $%d", idx)
		args = append(args, p.UserID)
		idx++
	}
	if p.Target != "" {
		where += fmt.Sprintf(" AND target = $%d", idx)
		args = append(args, p.Target)
		idx++
	}
	if p.From != "" {
		ft, ferr := parseAuditTime(p.From)
		if ferr != nil {
			return nil, 0, ferr
		}
		where += fmt.Sprintf(" AND created_at >= $%d", idx)
		args = append(args, ft)
		idx++
	}
	if p.To != "" {
		tt, terr := parseAuditTime(p.To)
		if terr != nil {
			return nil, 0, terr
		}
		where += fmt.Sprintf(" AND created_at <= $%d", idx)
		args = append(args, tt)
		idx++
	}

	var total int
	if err := database.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	offset := (p.Page - 1) * p.Limit
	if offset < 0 {
		offset = 0
	}
	listArgs := append(append([]interface{}{}, args...), p.Limit, offset)
	query := `
		SELECT id, user_id, action, target, ip, details, created_at
		FROM audit_log WHERE ` + where + `
		ORDER BY created_at DESC
		LIMIT $` + fmt.Sprintf("%d", idx) + ` OFFSET $` + fmt.Sprintf("%d", idx+1)
	rows, err := database.Query(query, listArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	entries := []AuditLogRow{}
	for rows.Next() {
		var e AuditLogRow
		var uid sql.NullString
		var details []byte
		if err := rows.Scan(&e.ID, &uid, &e.Action, &e.Target, &e.IP, &details, &e.CreatedAt); err != nil {
			return nil, 0, err
		}
		if uid.Valid {
			e.UserID = uid.String
		}
		if len(details) > 0 {
			e.Details = details
		} else {
			e.Details = json.RawMessage("null")
		}
		entries = append(entries, e)
	}
	return entries, total, nil
}

func parseAuditTime(s string) (string, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format(time.RFC3339), nil
		}
	}
	return "", fmt.Errorf("invalid time filter value %q", s)
}
