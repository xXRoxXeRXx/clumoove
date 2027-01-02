package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"backend/internal/backup"
	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/jobrules"
	"backend/internal/oauth"
	"backend/internal/restore"
	"backend/internal/scheduler"
	"backend/internal/storage"
	"backend/internal/targetpath"

	"github.com/google/uuid"
)

type backupScheduleAndTuning struct {
	CronExpression string `json:"cron_expression"`
	Timezone       string `json:"timezone"`
	RetentionCount int    `json:"retention_count"`
	Threads        int    `json:"threads"`
}

type createBackupRequest struct {
	SourceProfileID string   `json:"source_profile_id"`
	TargetProfileID string   `json:"target_profile_id"`
	ResourceType    string   `json:"resource_type"`
	SelectedPaths   []string `json:"selected_paths"`
	TargetDir       string   `json:"target_dir"`
	backupScheduleAndTuning
	backupEncryptionChoice
}

type createRestorePreviewRequest struct {
	RetryRestoreJobID    string            `json:"retry_restore_job_id"`
	TargetProfileID      string            `json:"target_profile_id"`
	TargetProvider       string            `json:"target_provider"`
	TargetURL            string            `json:"target_url"`
	TargetUsername       string            `json:"target_username"`
	TargetPassword       string            `json:"target_password"`
	TargetRefreshToken   string            `json:"target_refresh_token"`
	TargetTokenExpiresIn int               `json:"target_token_expires_in"`
	SelectedPaths        []string          `json:"selected_paths"`
	TargetRoot           string            `json:"target_root"`
	MailFolderMapping    map[string]string `json:"mail_folder_mapping"`
	ConflictStrategy     string            `json:"conflict_strategy"`
	Threads              int               `json:"threads"`
	BandwidthMbps        int               `json:"bandwidth_mbps"`
}

type restoreMailFoldersRequest struct {
	TargetProfileID      string   `json:"target_profile_id"`
	TargetProvider       string   `json:"target_provider"`
	TargetURL            string   `json:"target_url"`
	TargetUsername       string   `json:"target_username"`
	TargetPassword       string   `json:"target_password"`
	TargetRefreshToken   string   `json:"target_refresh_token"`
	TargetTokenExpiresIn int      `json:"target_token_expires_in"`
	SelectedPaths        []string `json:"selected_paths"`
}

type startRestoreRequest struct {
	// Passphrase is required for encrypted backups and ignored for others.
	Passphrase passphraseInput `json:"passphrase"`
}

type createBackupVerifyRequest struct {
	Mode        string `json:"mode"`
	ByteBudget  *int64 `json:"byte_budget"`
	ConfirmFull bool   `json:"confirm_full"`
}

func (api *backupAPI) handleListBackups(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	jobs, err := api.backups.ListBackupJobsForOwnerContext(r.Context(), userID)
	if err != nil {
		api.logf(r, "list backup jobs failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if jobs == nil {
		jobs = []db.BackupJob{}
	}
	writeJSON(w, http.StatusOK, jobs)
}

func (api *backupAPI) handleGetBackup(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeValidationError(w, ErrBackupIDMissing)
		return
	}
	job, err := api.backups.GetBackupJobForOwnerContext(r.Context(), id, userID)
	if err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	if err != nil {
		api.logf(r, "get backup job failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (api *backupAPI) handleListBackupSnapshots(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	id, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	snapshots, err := api.backups.ListVisibleBackupSnapshotsContext(r.Context(), id)
	if err != nil {
		api.logf(r, "list backup snapshots failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if snapshots == nil {
		snapshots = []db.BackupSnapshot{}
	}
	writeJSON(w, http.StatusOK, snapshots)
}

func (api *backupAPI) handleListBackupSnapshotItems(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	id, snapshotID := r.PathValue("id"), r.PathValue("snapshotID")
	if id == "" || snapshotID == "" {
		writeValidationError(w, ErrBackupIDMissing)
		return
	}
	if !api.requireBackupOwnership(w, r, id, userID) {
		return
	}
	directory := strings.TrimPrefix(r.URL.Query().Get("path"), "/")
	items, err := api.backups.ListBackupSnapshotChildrenContext(r.Context(), id, snapshotID, directory)
	if err != nil {
		// Invalid paths and a snapshot outside this backup are deliberately not
		// distinguishable from an absent catalog item.
		if _, pathErr := db.NormalizeBackupSnapshotPath(directory); directory != "" && pathErr != nil {
			writeValidationError(w, ErrFolderPathInvalid)
			return
		}
		api.logf(r, "list backup snapshot items failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if items == nil {
		items = []db.BackupSnapshotItem{}
	}
	writeJSON(w, http.StatusOK, items)
}

type searchBackupSnapshotRequest struct {
	Subject string `json:"subject"`
	Sender  string `json:"sender"`
	From    string `json:"from"`
	To      string `json:"to"`
	Limit   int    `json:"limit"`
	Offset  int    `json:"offset"`
}

func parseSnapshotSearchTime(raw string, endOfRange bool) (*time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, true
	}
	if day, err := time.Parse("2006-01-02", trimmed); err == nil {
		utc := day.UTC()
		if endOfRange {
			utc = utc.AddDate(0, 0, 1)
		}
		return &utc, true
	}
	if ts, err := time.Parse(time.RFC3339, trimmed); err == nil {
		utc := ts.UTC()
		if endOfRange {
			utc = utc.Add(time.Nanosecond)
		}
		return &utc, true
	}
	return nil, false
}

func (api *backupAPI) handleSearchBackupSnapshotItems(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	id, snapshotID := r.PathValue("id"), r.PathValue("snapshotID")
	if id == "" || snapshotID == "" {
		writeValidationError(w, ErrBackupIDMissing)
		return
	}
	if !api.requireBackupOwnership(w, r, id, userID) {
		return
	}
	var req searchBackupSnapshotRequest
	if !decodeOptionalJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}
	if req.Limit < 0 || req.Offset < 0 {
		writeValidationError(w, ErrInvalidBody)
		return
	}
	fromTime, ok := parseSnapshotSearchTime(req.From, false)
	if !ok {
		writeValidationError(w, ErrInvalidBody)
		return
	}
	toTime, ok := parseSnapshotSearchTime(req.To, true)
	if !ok {
		writeValidationError(w, ErrInvalidBody)
		return
	}
	if fromTime != nil && toTime != nil && !fromTime.Before(*toTime) {
		writeValidationError(w, ErrInvalidBody)
		return
	}

	page, err := api.backups.SearchBackupSnapshotItemsContext(r.Context(), id, snapshotID, db.BackupSnapshotSearchFilter{
		Subject: req.Subject,
		Sender:  req.Sender,
		From:    fromTime,
		To:      toTime,
		Limit:   req.Limit,
		Offset:  req.Offset,
	})
	if err != nil {
		// Deliberately never log search terms (subject, sender, dates).
		api.logf(r, "search backup snapshot items failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if page.Items == nil {
		page.Items = []db.BackupSnapshotItem{}
	}
	writeJSON(w, http.StatusOK, page)
}

func (api *backupAPI) handleCreateRestorePreview(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "restore-preview", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	backupID, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	snapshotID := r.PathValue("snapshotID")
	if snapshotID == "" {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	var req createRestorePreviewRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}
	targetSnap, err := api.profiles.SnapshotRequest(r.Context(), userID, requestConnectionInput{
		ProfileID:      req.TargetProfileID,
		NormalizeURL:   true,
		Provider:       req.TargetProvider,
		URL:            req.TargetURL,
		Username:       req.TargetUsername,
		Password:       req.TargetPassword,
		RefreshToken:   req.TargetRefreshToken,
		TokenExpiresIn: req.TargetTokenExpiresIn,
	})
	if err != nil {
		writeRequestSnapshotErrorWith(w, r, api.logf, "resolve restore target connection", err)
		return
	}
	targetProfileID := targetSnap.ProfileID
	if targetSnap.Provider == "" || !storage.IsValidProvider(targetSnap.Provider) {
		writeValidationError(w, ErrProviderUnsupported)
		return
	}
	if !storage.ProviderSupportsJob(targetSnap.Provider, storage.JobKindRestore) {
		writeValidationError(w, ErrImmichBackupUnsupported)
		return
	}
	if err := storage.ValidateProviderURL(targetSnap.Provider, targetSnap.URL); err != nil {
		writeValidationError(w, providerURLErrorCode(err, ErrProviderUnsupported))
		return
	}
	if oauth.UsesOAuth(targetSnap.Provider, targetSnap.URL) && !targetSnap.HasRefreshToken {
		writeValidationError(w, ErrRefreshTokenMissing)
		return
	}
	if req.TargetProfileID == "" && targetSnap.Provider != "local" && !targetSnap.HasPassword {
		writeValidationError(w, ErrMissingRequiredFields)
		return
	}
	paths, valid := normalizeRestoreSnapshotPaths(req.SelectedPaths)
	if !valid {
		writeValidationError(w, ErrBackupPathsInvalid)
		return
	}
	targetRoot, valid := jobrules.NormalizePath(req.TargetRoot)
	if !valid {
		writeValidationError(w, ErrFolderPathInvalid)
		return
	}
	if strings.Contains("/"+strings.Trim(targetRoot, "/")+"/", "/.clumoove-backup/") {
		writeValidationError(w, ErrRestoreRepositoryOverlap)
		return
	}
	backupJob, err := api.backups.GetBackupJobForOwnerContext(r.Context(), backupID, userID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	if err != nil {
		api.logf(r, "load backup job failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !storage.ProviderSupportsResourceType(targetSnap.Provider, backupJob.EffectiveResourceType()) {
		writeValidationError(w, ErrProviderUnsupported)
		return
	}
	var normalizedMailMapping db.StringMap
	if len(req.MailFolderMapping) > 0 {
		if backupJob.EffectiveResourceType() != db.MailBackupResourceType {
			writeValidationError(w, ErrInvalidResourceType)
			return
		}
		normalizedMailMapping = make(db.StringMap, len(req.MailFolderMapping))
		for src, tgt := range req.MailFolderMapping {
			if err := storage.ValidateMailFolderPath(src); err != nil {
				writeValidationError(w, ErrMailFolderMappingInvalid)
				return
			}
			if err := storage.ValidateMailFolderPath(tgt); err != nil {
				writeValidationError(w, ErrMailFolderMappingInvalid)
				return
			}
			normalizedMailMapping[storage.NormalizeMailFolderPath(src)] = storage.NormalizeMailFolderPath(tgt)
		}
	}
	// The paths are compared first, because comparing OAuth accounts can need a
	// request to the provider.
	overlapKind, overlapRelTarget := classifyRestoreTargetOverlap(resolveBackupTargetDir(backupJob), targetRoot, paths, targetSnap.Provider)
	if overlapKind != restoreTargetNoOverlap {
		same, err := api.restoresToBackupAccount(r.Context(), backupJob, targetSnap)
		if err != nil {
			api.logf(r, "compare restore target account failed: %v", err)
			writeError(w, http.StatusBadGateway, ErrBackupConnectionFailed)
			return
		}
		if !same {
			overlapKind = restoreTargetNoOverlap
		}
	}
	if overlapKind == restoreTargetOverlaps {
		writeValidationError(w, ErrRestoreRepositoryOverlap)
		return
	}
	defaultConflict := "RENAME"
	if backupJob.EffectiveResourceType() == db.MailBackupResourceType {
		defaultConflict = "SKIP"
	}
	if req.ConflictStrategy, err = jobrules.ConflictStrategyOrDefault(req.ConflictStrategy, defaultConflict); err != nil {
		writeJobRuleError(w, err)
		return
	}
	if !storage.ProviderSupportsTargetConflictStrategy(targetSnap.Provider, req.ConflictStrategy) {
		writeValidationError(w, ErrConflictStrategyInvalid)
		return
	}
	if req.Threads == 0 && backupJob.EffectiveResourceType() == db.MailBackupResourceType {
		req.Threads = 4
	}
	if req.Threads, err = jobrules.ThreadsOrDefault(req.Threads); err != nil {
		writeJobRuleError(w, err)
		return
	}
	if err := jobrules.CheckBandwidth(req.BandwidthMbps); err != nil {
		writeJobRuleError(w, err)
		return
	}
	exists, err := api.backups.BackupSnapshotRestorableContext(r.Context(), backupID, snapshotID)
	if err != nil {
		api.logf(r, "check restore snapshot failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !exists {
		writeError(w, http.StatusNotFound, ErrRestoreSnapshotUnavailable)
		return
	}
	if overlapKind == restoreTargetNeedsSnapshotCheck {
		hitsTarget, err := api.backups.AnyBackupSnapshotPathPrefixContext(r.Context(), backupID, snapshotID, strings.Count(overlapRelTarget, "/")+1, func(prefix string) bool {
			return snapshotPathSelected(prefix, paths) && restoredSnapshotPath(prefix, targetSnap.Provider) == overlapRelTarget
		})
		if err != nil {
			api.logf(r, "check restore target overlap failed: %v", err)
			writeError(w, http.StatusInternalServerError, ErrInternalError)
			return
		}
		if hitsTarget {
			writeValidationError(w, ErrRestoreRepositoryOverlap)
			return
		}
	}
	passwordEncrypted := targetSnap.Creds.PasswordEncrypted
	refreshEncrypted := targetSnap.Creds.RefreshTokenEncrypted
	expiresAt := targetSnap.TokenExpiresAt
	megaSessionID := targetSnap.Creds.MegaSessionIDEncrypted
	megaMasterKey := targetSnap.Creds.MegaMasterKeyEncrypted
	identity := "direct:" + strings.ToLower(targetSnap.Provider) + ":" + strings.ToLower(strings.TrimSpace(targetSnap.URL)) + ":" + strings.ToLower(strings.TrimSpace(targetSnap.Username))
	if targetProfileID.Valid {
		identity = "profile:" + targetProfileID.String + ":" + strings.ToLower(targetSnap.Provider) + ":" + strings.ToLower(strings.TrimSpace(targetSnap.URL)) + ":" + strings.ToLower(strings.TrimSpace(targetSnap.Username))
	}
	retryJobID := sql.NullString{}
	if req.RetryRestoreJobID != "" {
		retrySource, retryErr := api.restores.GetRestoreRetrySourceContext(r.Context(), req.RetryRestoreJobID, userID)
		if retryErr != nil || retrySource.Active || retrySource.SourceBackupRef != backupID || retrySource.SourceSnapshotRef != snapshotID {
			writeConflictError(w, ErrRestorePreviewInvalidState)
			return
		}
		fingerprint, fingerprintErr := db.RestoreConfigFingerprintWithMailMapping(snapshotID, db.StringArray(paths), targetSnap.Provider, targetRoot, identity, req.ConflictStrategy, normalizedMailMapping)
		if fingerprintErr != nil || !bytes.Equal(fingerprint[:], retrySource.ConfigFingerprint) {
			writeConflictError(w, ErrRestorePreviewInvalidState)
			return
		}
		retryJobID = sql.NullString{String: req.RetryRestoreJobID, Valid: true}
	}
	previewID, err := api.restores.CreateRestorePreviewContext(r.Context(), &db.RestorePreview{UserID: userID, BackupJobID: backupID, BackupSnapshotID: snapshotID, RetryRestoreJobID: retryJobID, TargetProfileID: targetProfileID, SelectedPaths: db.StringArray(paths), TargetProvider: targetSnap.Provider, TargetURL: targetSnap.URL, TargetUsername: targetSnap.Username, TargetPasswordEncrypted: sql.NullString{String: passwordEncrypted, Valid: passwordEncrypted != ""}, TargetRefreshTokenEncrypted: refreshEncrypted, TargetTokenExpiresAt: expiresAt, TargetMegaSessionIDEncrypted: sql.NullString{String: megaSessionID, Valid: megaSessionID != ""}, TargetMegaMasterKeyEncrypted: sql.NullString{String: megaMasterKey, Valid: megaMasterKey != ""}, TargetConnectionIdentity: identity, TargetRoot: targetRoot, MailFolderMapping: normalizedMailMapping, ConflictStrategy: req.ConflictStrategy, Threads: req.Threads, BandwidthMbps: req.BandwidthMbps})
	if err != nil {
		api.logf(r, "create restore preview failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	api.writeAudit(r, db.AuditRestorePreviewCreated, previewID, userID, nil)
	writeJSON(w, http.StatusAccepted, map[string]string{"id": previewID})
}

func (api *backupAPI) handleRestoreMailFolders(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "restore-mail-folders", connectRateLimit, connectRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	backupID, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	snapshotID := r.PathValue("snapshotID")
	if snapshotID == "" {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	var req restoreMailFoldersRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}
	backupJob, err := api.backups.GetBackupJobForOwnerContext(r.Context(), backupID, userID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	if err != nil {
		api.logf(r, "load backup job failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if backupJob.EffectiveResourceType() != db.MailBackupResourceType {
		writeValidationError(w, ErrInvalidResourceType)
		return
	}
	selectedPaths := req.SelectedPaths
	if len(selectedPaths) == 0 {
		selectedPaths = []string{""}
	} else {
		var valid bool
		selectedPaths, valid = normalizeRestoreSnapshotPaths(selectedPaths)
		if !valid {
			writeValidationError(w, ErrBackupPathsInvalid)
			return
		}
	}
	exists, err := api.backups.BackupSnapshotRestorableContext(r.Context(), backupID, snapshotID)
	if err != nil {
		api.logf(r, "check restore snapshot failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !exists {
		writeError(w, http.StatusNotFound, ErrRestoreSnapshotUnavailable)
		return
	}

	targetConn, err := openRequestProviderWith[profileProvider](api.profiles, r, requestConnectionInput{
		ProfileID:      req.TargetProfileID,
		NormalizeURL:   true,
		Provider:       req.TargetProvider,
		URL:            req.TargetURL,
		Username:       req.TargetUsername,
		Password:       req.TargetPassword,
		RefreshToken:   req.TargetRefreshToken,
		TokenExpiresIn: req.TargetTokenExpiresIn,
	})
	if err != nil {
		writeRequestProviderBrowseErrorWith(w, r, api.logf, "handleRestoreMailFolders: failed to load target connection", ErrTargetUrlInvalid, err)
		return
	}
	defer targetConn.Close()
	if !storage.IsMailProvider(targetConn.Provider) {
		writeValidationError(w, ErrProviderUnsupported)
		return
	}
	targetLister, ok := targetConn.Client.(storage.MailFolderLister)
	if !ok {
		writeValidationError(w, ErrProviderUnsupported)
		return
	}

	tgtCtx, tgtCancel := context.WithTimeout(r.Context(), 20*time.Second)
	tgtOK, err := targetConn.Client.Connect(tgtCtx)
	tgtCancel()
	if !tgtOK {
		api.logf(r, "handleRestoreMailFolders: target connection failed for provider %s: %v", targetConn.Provider, err)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": connectionErrorCode(err, ErrTargetConnectionFailed)})
		return
	}

	listCtx, listCancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer listCancel()
	targetFolders, err := targetLister.ListMailFolders(listCtx)
	if err != nil {
		api.logf(r, "handleRestoreMailFolders: failed to list target mail folders (provider %s): %v", targetConn.Provider, err)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": connectionErrorCode(err, ErrListFailed)})
		return
	}

	snapshotFolderPaths, err := api.backups.ListBackupSnapshotMailFoldersContext(r.Context(), backupID, snapshotID, selectedPaths)
	if err != nil {
		api.logf(r, "handleRestoreMailFolders: failed to list snapshot mail folders: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	sourceFolders := make([]storage.MailFolder, 0, len(snapshotFolderPaths))
	for _, raw := range snapshotFolderPaths {
		norm := storage.NormalizeMailFolderPath(raw)
		if norm == "/" {
			continue
		}
		name := norm[strings.LastIndex(norm, "/")+1:]
		sourceFolders = append(sourceFolders, storage.MailFolder{
			Path: norm,
			Name: name,
			Role: storage.DetectMailFolderRole(norm, ""),
		})
	}
	defaultMapping, _ := storage.BuildDefaultMailFolderMapping(sourceFolders, targetFolders)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success":         true,
		"source_folders":  sourceFolders,
		"target_folders":  targetFolders,
		"default_mapping": defaultMapping,
	})
}

func (api *backupAPI) handleGetRestorePreview(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	preview, err := api.restores.GetRestorePreviewForOwnerContext(r.Context(), r.PathValue("previewID"), userID)
	if err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, ErrRestoreNotFound)
		return
	}
	if err != nil {
		api.logf(r, "get restore preview failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (api *backupAPI) handleCancelRestorePreview(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "restore-mutation", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	cancelled, err := api.restores.CancelRestorePreviewForOwnerContext(r.Context(), r.PathValue("previewID"), userID)
	if err != nil {
		api.logf(r, "cancel restore preview failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !cancelled {
		writeError(w, http.StatusNotFound, ErrRestoreNotFound)
		return
	}
	api.writeAudit(r, db.AuditRestorePreviewCancelled, r.PathValue("previewID"), userID, nil)
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func (api *backupAPI) handleConsumeRestorePreview(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "restore-consume", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	var req startRestoreRequest
	defer func() { clear(req.Passphrase) }()
	if !decodeOptionalJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}
	if len(req.Passphrase) > 0 && !api.allowPassphraseAttempt(w, r, userID) {
		return
	}
	job, run, err := restore.StartRun(r.Context(), api.restores, api.keyDerivations, api.encryptionKey, r.PathValue("previewID"), userID, req.Passphrase)
	if err != nil {
		if errors.Is(err, backuprepo.ErrWrongPassphrase) {
			api.auditRejectedRestorePassphrase(r, r.PathValue("previewID"), userID)
		}
		if api.writePassphraseError(w, r, err) {
			return
		}
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, db.ErrRestorePreviewNotFound) {
			writeError(w, http.StatusNotFound, ErrRestoreNotFound)
		} else if errors.Is(err, db.ErrRestorePreviewExpired) {
			writeConflictError(w, ErrRestorePreviewExpired)
		} else if errors.Is(err, db.ErrRestoreSnapshotUnavailable) || errors.Is(err, db.ErrRestorePreviewStale) || errors.Is(err, db.ErrRestoreRetryMismatch) {
			writeConflictError(w, ErrRestorePreviewStale)
		} else {
			writeConflictError(w, ErrRestorePreviewInvalidState)
		}
		return
	}
	api.writeAudit(r, db.AuditRestoreCreated, job.ID, userID, nil)
	api.writeAudit(r, db.AuditRestoreStarted, run.ID, userID, nil)
	writeJSON(w, http.StatusAccepted, map[string]string{"restore_job_id": job.ID, "restore_run_id": run.ID})
}

func (api *backupAPI) handleListRestoreRuns(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	runs, err := api.restores.ListRestoreRunsForOwnerContext(r.Context(), userID)
	if err != nil {
		api.logf(r, "list restore runs failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	writeJSON(w, http.StatusOK, runs)
}

func (api *backupAPI) handleGetRestoreRun(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	run, err := api.restores.GetRestoreRunForOwnerContext(r.Context(), r.PathValue("runID"), userID)
	if err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, ErrRestoreNotFound)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (api *backupAPI) handleRestoreRunStream(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	if !api.acquireBackupStream(w, r, userID, "restore-stream") {
		return
	}
	defer api.releaseBackupStream(userID)
	runID := r.PathValue("runID")
	run, err := api.restores.GetRestoreRunForOwnerContext(r.Context(), runID, userID)
	if err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, ErrRestoreNotFound)
		return
	}
	if err != nil {
		api.logf(r, "stream restore run failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	load := startingWith(run, func(ctx context.Context) (*db.RestoreRun, error) {
		return api.restores.GetRestoreRunForOwnerContext(ctx, runID, userID)
	})
	servePollingStream(w, r, api.logf, pollingStream{
		event:    "restore",
		interval: api.detailStreamPollInterval(),
		load: func(ctx context.Context) (any, bool, error) {
			current, err := load(ctx)
			return current, false, err
		},
	})
}

func (api *backupAPI) handleListRestoreRunItems(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	runID := r.PathValue("runID")
	if _, err := api.restores.GetRestoreRunForOwnerContext(r.Context(), runID, userID); err != nil {
		if err == sql.ErrNoRows {
			writeError(w, http.StatusNotFound, ErrRestoreNotFound)
			return
		}
		api.logf(r, "list restore run items ownership check failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	items, err := api.restores.ListRestoreItemsForOwnerContext(r.Context(), runID, userID)
	if err != nil {
		api.logf(r, "list restore items failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (api *backupAPI) handleCancelRestoreRun(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "restore-mutation", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	cancelled, err := api.restores.CancelRestoreRunForOwnerContext(r.Context(), r.PathValue("runID"), userID)
	if err != nil {
		api.logf(r, "cancel restore run failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !cancelled {
		writeConflictError(w, ErrRestorePreviewInvalidState)
		return
	}
	api.writeAudit(r, db.AuditRestoreCancelled, r.PathValue("runID"), userID, nil)
	writeJSON(w, http.StatusAccepted, map[string]bool{"success": true})
}

func (api *backupAPI) handleDeleteRestoreJob(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "restore-mutation", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	deleted, err := api.restores.DeleteRestoreJobForOwnerContext(r.Context(), r.PathValue("jobID"), userID)
	if err != nil {
		api.logf(r, "delete restore job failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !deleted {
		writeError(w, http.StatusNotFound, ErrRestoreNotFound)
		return
	}
	api.writeAudit(r, db.AuditRestoreDeleted, r.PathValue("jobID"), userID, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (api *backupAPI) handleDownloadRestoreReport(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	runID := r.PathValue("runID")
	run, err := api.restores.GetRestoreRunForOwnerContext(r.Context(), runID, userID)
	if err != nil {
		if err == sql.ErrNoRows {
			writeError(w, http.StatusNotFound, ErrRestoreNotFound)
			return
		}
		api.logf(r, "load restore report run failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if run.Status != "COMPLETED" && run.Status != "PARTIAL" && run.Status != "FAILED" && run.Status != "CANCELLED" {
		writeConflictError(w, ErrRestorePreviewInvalidState)
		return
	}
	items, err := api.restores.ListRestoreItemsForRunOwnerContext(r.Context(), runID, userID)
	if err != nil {
		api.logf(r, "create restore report failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=restore-report.csv")
	writer := csv.NewWriter(w)
	if err := writer.Write([]string{"source_path", "target_path", "status", "verification", "size_bytes", "error_code"}); err != nil {
		return
	}
	for _, item := range items {
		if err := writer.Write([]string{csvCell(item.SnapshotRelativePath), csvCell(item.TargetPath), item.Status, csvCell(item.VerificationKind.String), fmt.Sprintf("%d", item.SizeBytes), csvCell(item.ErrorCode.String)}); err != nil {
			return
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		api.logf(r, "write restore report failed: %v", err)
	}
}

func (api *backupAPI) requireOwnedBackupID(w http.ResponseWriter, r *http.Request, userID string) (string, bool) {
	backupID := r.PathValue("id")
	if backupID == "" {
		writeValidationError(w, ErrBackupIDMissing)
		return "", false
	}
	if !api.requireBackupOwnership(w, r, backupID, userID) {
		return "", false
	}
	return backupID, true
}

func (cfg backupScheduleAndTuning) rules() jobrules.BackupTuning {
	return jobrules.BackupTuning{
		CronExpression: cfg.CronExpression,
		Timezone:       cfg.Timezone,
		RetentionCount: cfg.RetentionCount,
		Threads:        cfg.Threads,
	}
}

func (api *backupAPI) handleCreateBackup(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "migration-sync-mutation", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	var req createBackupRequest
	defer func() { clear(req.Passphrase) }()
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}
	if req.SourceProfileID == "" || req.TargetProfileID == "" {
		writeValidationError(w, ErrMissingRequiredFields)
		return
	}
	if !req.backupEncryptionChoice.validate(w) {
		return
	}
	sourceSnap, err := api.profiles.SnapshotOwned(r.Context(), userID, req.SourceProfileID)
	if err != nil {
		api.writeBackupProfileResolutionError(w, err)
		return
	}
	targetSnap, err := api.profiles.SnapshotOwned(r.Context(), userID, req.TargetProfileID)
	if err != nil {
		api.writeBackupProfileResolutionError(w, err)
		return
	}
	source, sourcePersisted := sourceSnap.Profile, sourceSnap.Creds
	target, targetPersisted := targetSnap.Profile, targetSnap.Creds
	rules, nextRun, err := jobrules.NewBackup(jobrules.Backup{
		Source:        jobrules.Endpoint{Provider: source.Provider, URL: source.URL, HasRefreshToken: sourcePersisted.RefreshTokenEncrypted.Valid},
		Target:        jobrules.Endpoint{Provider: target.Provider, URL: target.URL, HasRefreshToken: targetPersisted.RefreshTokenEncrypted.Valid},
		ResourceType:  req.ResourceType,
		SameAccount:   backup.SameAccountForOverlap(connectionFromProfile(source), connectionFromProfile(target)),
		SelectedPaths: req.SelectedPaths,
		TargetDir:     req.TargetDir,
		BackupTuning:  req.backupScheduleAndTuning.rules(),
	}, time.Now())
	if err != nil {
		writeJobRuleError(w, err)
		return
	}
	if err := storage.ValidateProviderURL(source.Provider, source.URL); err != nil {
		writeValidationError(w, providerURLErrorCode(err, ErrProfileURLRequired))
		return
	}
	if err := storage.ValidateProviderURL(target.Provider, target.URL); err != nil {
		writeValidationError(w, providerURLErrorCode(err, ErrProfileURLRequired))
		return
	}
	repositoryID, err := uuid.NewRandom()
	if err != nil {
		api.logf(r, "generate backup repository ID failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	// Deriving the key is expensive, so nothing after this rejects the request.
	keys, err := api.newRepositoryKeys(r.Context(), repositoryID.String(), req.backupEncryptionChoice)
	if err != nil {
		if !api.writePassphraseError(w, r, err) {
			api.logf(r, "create backup keys failed: %v", err)
			writeError(w, http.StatusInternalServerError, ErrInternalError)
		}
		return
	}
	id, err := api.backups.CreateBackupJobContext(r.Context(), db.CreateBackupJobParams{
		UserID: userID,
		Source: db.BackupConnectionSnapshot{
			ProfileID:              req.SourceProfileID,
			Provider:               source.Provider,
			URL:                    source.URL,
			Username:               source.Username,
			PasswordEncrypted:      sourcePersisted.PasswordEncrypted,
			RefreshTokenEncrypted:  sourcePersisted.RefreshTokenEncrypted,
			TokenExpiresAt:         source.TokenExpiresAt,
			MegaSessionIDEncrypted: nullableEncrypted(sourcePersisted.MegaSessionIDEncrypted),
			MegaMasterKeyEncrypted: nullableEncrypted(sourcePersisted.MegaMasterKeyEncrypted),
		},
		Target: db.BackupConnectionSnapshot{
			ProfileID:              req.TargetProfileID,
			Provider:               target.Provider,
			URL:                    target.URL,
			Username:               target.Username,
			PasswordEncrypted:      targetPersisted.PasswordEncrypted,
			RefreshTokenEncrypted:  targetPersisted.RefreshTokenEncrypted,
			TokenExpiresAt:         target.TokenExpiresAt,
			MegaSessionIDEncrypted: nullableEncrypted(targetPersisted.MegaSessionIDEncrypted),
			MegaMasterKeyEncrypted: nullableEncrypted(targetPersisted.MegaMasterKeyEncrypted),
		},
		ResourceType:   rules.ResourceType,
		SelectedPaths:  db.StringArray(rules.SelectedPaths),
		TargetDir:      rules.TargetDir,
		CronExpression: rules.CronExpression,
		Timezone:       rules.Timezone,
		RetentionCount: rules.RetentionCount,
		Threads:        rules.Threads,
		RepositoryID:   repositoryID.String(),
		KeyPair:        keys,
		NextRun:        nextRun,
	})
	if err != nil {
		api.logf(r, "create backup job failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	api.writeAudit(r, db.AuditBackupCreated, id, userID, map[string]interface{}{"source_provider": source.Provider, "target_provider": target.Provider})
	writeJSON(w, http.StatusOK, map[string]string{"id": id})
}

func (api *backupAPI) writeBackupProfileResolutionError(w http.ResponseWriter, err error) {
	if errors.Is(err, errProfileNotFound) || errors.Is(err, errProfileNotOwned) {
		writeError(w, http.StatusNotFound, ErrProfileNotFound)
		return
	}
	writeError(w, http.StatusInternalServerError, ErrBackupConnectionFailed)
}

func nullableEncrypted(value string) sql.NullString {
	return sql.NullString{String: value, Valid: value != ""}
}

func connectionFromProfile(p *db.ConnectionProfile) backup.Connection {
	return backup.Connection{
		Provider:  p.Provider,
		URL:       p.URL,
		Username:  p.Username,
		ProfileID: p.ID,
		OAuthUser: p.OAuthUser,
	}
}

func nullStringValue(value sql.NullString) string {
	if !value.Valid {
		return ""
	}
	return value.String
}

type restoreTargetOverlap int

const (
	restoreTargetNoOverlap restoreTargetOverlap = iota
	restoreTargetOverlaps
	restoreTargetNeedsSnapshotCheck
)

// resolveBackupTargetDir returns the normalized dedicated target directory of a
// backup job, falling back to the prefix before /.clumoove-backup/ in
// RepositoryRoot when TargetDir is unset.
func resolveBackupTargetDir(job *db.BackupJob) string {
	if dir, ok := jobrules.NormalizePath(job.TargetDir); ok {
		return dir
	}
	if idx := strings.Index(job.RepositoryRoot, "/.clumoove-backup/"); idx >= 0 {
		prefix := job.RepositoryRoot[:idx]
		if prefix == "" {
			return "/"
		}
		if dir, ok := jobrules.NormalizePath(prefix); ok {
			return dir
		}
	}
	return ""
}

// restoredSnapshotPath returns the folded path, relative to the target root,
// that the restore worker writes a snapshot path to.
func restoredSnapshotPath(snapshotPath, provider string) string {
	if snapshotPath == "" {
		return ""
	}
	return targetpath.Fold(targetpath.Plan(snapshotPath, "", provider), provider)
}

// snapshotPathSelected reports whether snapshotPath is one of selectedPaths or
// lies below one. The empty path selects the whole snapshot.
func snapshotPathSelected(snapshotPath string, selectedPaths []string) bool {
	for _, selected := range selectedPaths {
		if selected == "" || snapshotPath == selected || strings.HasPrefix(snapshotPath, selected+"/") {
			return true
		}
	}
	return false
}

// classifyRestoreTargetOverlap checks whether restoring selectedPaths into
// targetRoot can write into backupTargetDir on the same connection of provider.
// When targetRoot is a strict ancestor of backupTargetDir and a selected path
// is restored to an ancestor of it, only the snapshot can tell. It then returns
// restoreTargetNeedsSnapshotCheck and the folded path of backupTargetDir
// relative to targetRoot, to compare with restoredSnapshotPath.
func classifyRestoreTargetOverlap(backupTargetDir, targetRoot string, selectedPaths []string, provider string) (restoreTargetOverlap, string) {
	if backupTargetDir == "" {
		return restoreTargetNoOverlap, ""
	}
	backupTargetDir, targetRoot = targetpath.Fold(backupTargetDir, provider), targetpath.Fold(targetRoot, provider)
	if jobrules.PathContains(backupTargetDir, targetRoot) {
		return restoreTargetOverlaps, ""
	}
	if !jobrules.PathContains(targetRoot, backupTargetDir) {
		return restoreTargetNoOverlap, ""
	}
	relTarget := strings.TrimPrefix(strings.TrimPrefix(backupTargetDir, targetRoot), "/")
	needsSnapshotCheck := false
	for _, selected := range selectedPaths {
		restored := restoredSnapshotPath(selected, provider)
		if restored == relTarget || strings.HasPrefix(restored, relTarget+"/") {
			return restoreTargetOverlaps, ""
		}
		if restored == "" || strings.HasPrefix(relTarget, restored+"/") {
			needsSnapshotCheck = true
		}
	}
	if needsSnapshotCheck {
		return restoreTargetNeedsSnapshotCheck, relTarget
	}
	return restoreTargetNoOverlap, ""
}

// restoresToBackupAccount reports whether a restore target leads to the account
// that the backup job has recorded for its repository. A saved connection can be
// edited after the job copied it, so an equal profile ID alone proves nothing.
func (api *backupAPI) restoresToBackupAccount(ctx context.Context, job *db.BackupJob, target requestConnectionSnapshot) (bool, error) {
	jobConn := backup.Connection{
		Provider:  job.TargetProvider,
		URL:       job.TargetURL,
		Username:  job.TargetUsername,
		ProfileID: nullStringValue(job.TargetProfileID),
		AccountID: nullStringValue(job.TargetAccountID),
	}
	targetConn := backup.Connection{
		Provider:  target.Provider,
		URL:       target.URL,
		Username:  target.Username,
		ProfileID: nullStringValue(target.ProfileID),
	}
	provider := strings.ToLower(strings.TrimSpace(target.Provider))
	if strings.EqualFold(job.TargetProvider, target.Provider) &&
		oauth.IsProvider(provider) &&
		provider != "sharepoint" &&
		job.TargetAccountID.Valid {
		account, err := api.profiles.snapshotOAuthAccount(ctx, target)
		if err != nil {
			return false, err
		}
		if account.ID == "" {
			return false, errors.New("provider did not report an account ID")
		}
		targetConn.AccountID = account.ID
	}
	return backup.SameAccountForOverlap(jobConn, targetConn), nil
}

func (api *backupAPI) handleCreateBackupVerify(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "backup-verify", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	backupID, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	var req createBackupVerifyRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}
	if req.Mode != db.BackupVerifyMetadata && req.Mode != db.BackupVerifyBudgeted && req.Mode != db.BackupVerifyFull {
		writeValidationError(w, ErrBackupVerifyInvalid)
		return
	}
	if req.Mode == db.BackupVerifyBudgeted && (req.ByteBudget == nil || *req.ByteBudget < 64<<20 || *req.ByteBudget > 1<<40) {
		writeValidationError(w, ErrBackupVerifyInvalid)
		return
	}
	if req.Mode != db.BackupVerifyBudgeted && req.ByteBudget != nil {
		writeValidationError(w, ErrBackupVerifyInvalid)
		return
	}
	if req.Mode == db.BackupVerifyFull && !req.ConfirmFull {
		writeValidationError(w, ErrBackupVerifyInvalid)
		return
	}
	id, err := api.backups.CreateBackupVerifyContext(r.Context(), backupID, userID, req.Mode, req.ByteBudget)
	if err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	if err != nil {
		writeValidationError(w, ErrBackupVerifyInvalid)
		return
	}
	api.writeAudit(r, db.AuditRepositoryCheckCreated, id, userID, nil)
	writeJSON(w, http.StatusAccepted, map[string]string{"id": id})
}

func (api *backupAPI) handleCancelBackupVerify(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "backup-verify", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	backupID, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	verifyID := r.PathValue("verifyID")
	if verifyID == "" {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	check, err := api.backups.GetBackupVerifyForOwnerContext(r.Context(), verifyID, userID)
	if err == sql.ErrNoRows || (check != nil && check.BackupJobID != backupID) {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	if err != nil {
		api.logf(r, "verify check lookup failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	cancelled, err := api.backups.CancelBackupVerifyForOwnerContext(r.Context(), verifyID, userID)
	if err != nil {
		api.logf(r, "cancel repository check failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !cancelled {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	api.writeAudit(r, db.AuditRepositoryCheckCancelled, verifyID, userID, nil)
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func (api *backupAPI) handleListBackupVerifies(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	backupID, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	checks, err := api.backups.ListBackupVerifiesForOwnerContext(r.Context(), backupID, userID)
	if err != nil {
		api.logf(r, "list repository checks failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	writeJSON(w, http.StatusOK, checks)
}

func (api *backupAPI) handleGetBackupVerify(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	backupID, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	verifyID := r.PathValue("verifyID")
	if verifyID == "" {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	check, err := api.backups.GetBackupVerifyForOwnerContext(r.Context(), verifyID, userID)
	if err == sql.ErrNoRows || (check != nil && check.BackupJobID != backupID) {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	if err != nil {
		api.logf(r, "get repository check failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	writeJSON(w, http.StatusOK, check)
}

func (api *backupAPI) handleBackupVerifyStream(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	backupID, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	verifyID := r.PathValue("verifyID")
	if verifyID == "" {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	if !api.acquireBackupStream(w, r, userID, "backup-verify-stream") {
		return
	}
	defer api.releaseBackupStream(userID)
	check, err := api.backups.GetBackupVerifyForOwnerContext(r.Context(), verifyID, userID)
	if err == sql.ErrNoRows || (check != nil && check.BackupJobID != backupID) {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	if err != nil {
		api.logf(r, "stream repository check failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	load := startingWith(check, func(ctx context.Context) (*db.BackupMaintenance, error) {
		return api.backups.GetBackupVerifyForOwnerContext(ctx, verifyID, userID)
	})
	servePollingStream(w, r, api.logf, pollingStream{
		event:    "repository-check",
		interval: api.detailStreamPollInterval(),
		load: func(ctx context.Context) (any, bool, error) {
			current, err := load(ctx)
			return current, false, err
		},
	})
}

func (api *backupAPI) handleRunBackup(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "migration-sync-mutation", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	id, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	claim, err := api.backups.ClaimBackupJobPassContext(r.Context(), id, "manual", nil)
	if err != nil {
		api.logf(r, "claim backup run failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if claim.Outcome != db.BackupClaimed {
		writeConflictError(w, ErrBackupInvalidState)
		return
	}
	api.writeAudit(r, db.AuditBackupStarted, id, userID, nil)
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

// handleDeleteBackup starts durable repository cleanup. It intentionally does
// not remove the catalog synchronously: worker-side cleanup owns decrypted
// target credentials and can retry provider failures safely.
func (api *backupAPI) handleDeleteBackup(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "migration-sync-mutation", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	id, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	started, err := api.backups.RequestBackupRepositoryDeletionContext(r.Context(), id, userID)
	if err != nil {
		api.logf(r, "request backup repository deletion failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !started {
		writeConflictError(w, ErrBackupInvalidState)
		return
	}
	api.writeAudit(r, db.AuditBackupDeleted, id, userID, nil)
	writeJSON(w, http.StatusAccepted, map[string]bool{"success": true})
}

func (api *backupAPI) handlePauseBackup(w http.ResponseWriter, r *http.Request) {
	api.handleBackupStateChange(w, r, true)
}

func (api *backupAPI) handleResumeBackup(w http.ResponseWriter, r *http.Request) {
	api.handleBackupStateChange(w, r, false)
}

func (api *backupAPI) handleBackupStateChange(w http.ResponseWriter, r *http.Request, pause bool) {
	if !api.allowRateLimit(r, "migration-sync-mutation", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	id, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	var changed bool
	var err error
	if pause {
		changed, err = api.backups.PauseBackupJobContext(r.Context(), id, userID)
	} else {
		changed, err = api.backups.ResumeBackupJobContext(r.Context(), id, userID, func(cronExpression, timezone string) (time.Time, error) {
			return scheduler.NextRunInLocation(cronExpression, timezone, time.Now())
		})
	}
	if err != nil {
		api.logf(r, "change backup state failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !changed {
		writeConflictError(w, ErrBackupInvalidState)
		return
	}
	if pause {
		api.writeAudit(r, db.AuditBackupPaused, id, userID, nil)
	} else {
		api.writeAudit(r, db.AuditBackupResumed, id, userID, nil)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func normalizeRestoreSnapshotPaths(paths []string) ([]string, bool) {
	if len(paths) == 0 {
		return nil, false
	}
	seen := make(map[string]struct{}, len(paths))
	for _, value := range paths {
		clean := strings.TrimPrefix(value, "/")
		if clean != "" {
			var err error
			clean, err = db.NormalizeBackupSnapshotPath(clean)
			if err != nil {
				return nil, false
			}
		}
		if _, exists := seen[clean]; exists {
			return nil, false
		}
		seen[clean] = struct{}{}
	}
	normalized := make([]string, 0, len(seen))
	for value := range seen {
		for other := range seen {
			if value != other && strings.HasPrefix(other, value+"/") {
				return nil, false
			}
		}
		normalized = append(normalized, value)
	}
	sort.Strings(normalized)
	return normalized, true
}

func (api *backupAPI) handleListBackupRuns(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	id, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}
	runs, err := api.backups.ListBackupRunsForOwnerContext(r.Context(), id, userID)
	if err != nil {
		api.logf(r, "list backup runs failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if runs == nil {
		runs = []db.BackupRun{}
	}
	writeJSON(w, http.StatusOK, runs)
}

type updateBackupRequest = backupScheduleAndTuning

func (api *backupAPI) handleUpdateBackup(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "migration-sync-mutation", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	id, ok := api.requireOwnedBackupID(w, r, userID)
	if !ok {
		return
	}

	var req updateBackupRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}

	nextRun, err := jobrules.CheckBackupTuning(req.rules(), time.Now())
	if err != nil {
		writeJobRuleError(w, err)
		return
	}

	err = api.backups.UpdateBackupJobContext(r.Context(), id, userID, req.CronExpression, req.Timezone, req.RetentionCount, req.Threads, &nextRun)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, ErrBackupNotFound)
		return
	}
	if err != nil {
		api.logf(r, "update backup job failed: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	job, err := api.backups.GetBackupJobForOwnerContext(r.Context(), id, userID)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]bool{"success": true})
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (api *backupAPI) handleBackupStream(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}

	if !api.acquireBackupStream(w, r, userID, "backup-stream") {
		return
	}
	defer api.releaseBackupStream(userID)

	servePollingStream(w, r, api.logf, pollingStream{
		event:            "backup_jobs",
		interval:         api.listStreamPollInterval(),
		retryFailedLoads: true,
		load: func(ctx context.Context) (any, bool, error) {
			jobs, err := api.backups.ListBackupJobsForOwnerContext(ctx, userID)
			if jobs == nil {
				jobs = []db.BackupJob{}
			}
			return jobs, false, err
		},
	})
}
