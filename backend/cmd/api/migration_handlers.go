package main

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"backend/internal/auth"
	"backend/internal/db"
	"backend/internal/jobrules"
	"backend/internal/processor"
	"backend/internal/queue"
	"backend/internal/sanitize"
	"backend/internal/storage"
)

type BrowseRequest struct {
	SourceURL       string `json:"source_url"`
	SourceUsername  string `json:"source_username"`
	SourcePassword  string `json:"source_password"`
	SourceProvider  string `json:"source_provider"`
	SourceProfileID string `json:"source_profile_id"`
	ResourceType    string `json:"resource_type"`
	Path            string `json:"path"`
}

type migrationBrowser interface {
	profileProvider
	GetDirectoryListing(context.Context, string, string) ([]storage.CloudResource, error)
}

type migrationDirectoryCreator interface {
	profileProvider
	CreateDirectory(context.Context, string, string) error
}

func normalizeProviderURL(provider, urlStr string) string {
	if provider == "magentacloud" {
		return "https://magentacloud.de/remote.php/webdav"
	}
	if provider == "gmail" && strings.TrimSpace(urlStr) == "" {
		return "imaps://imap.gmail.com:993"
	}
	return urlStr
}

func (api *migrationAPI) handleBrowse(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "browse", connectRateLimit, connectRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	var req BrowseRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}

	if req.ResourceType != "calendars" && req.ResourceType != "contacts" && req.ResourceType != "files" && req.ResourceType != "mails" {
		writeError(w, http.StatusBadRequest, ErrInvalidResourceType)
		return
	}

	sourceConn, err := openRequestProviderWith[migrationBrowser](api.profiles, r, requestConnectionInput{
		ProfileID:       req.SourceProfileID,
		DefaultProvider: "nextcloud",
		NormalizeURL:    true,
		Provider:        req.SourceProvider,
		URL:             req.SourceURL,
		Username:        req.SourceUsername,
		Password:        req.SourcePassword,
	})
	if err != nil {
		writeRequestProviderBrowseErrorWith(w, r, api.logf, "handleBrowse: failed to load source profile", ErrSourceUrlInvalid, err)
		return
	}
	defer sourceConn.Close()
	sourceClient := sourceConn.Client

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	ok, err := sourceClient.Connect(ctx)
	if !ok {
		api.logf(r, "handleBrowse: source connection failed for provider %s: %v", sourceConn.Provider, err)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": connectionErrorCode(err, ErrSourceConnectionFailed)})
		return
	}

	reqPath := req.Path
	if reqPath == "" {
		reqPath = "/"
	}

	items, err := sourceClient.GetDirectoryListing(ctx, req.ResourceType, reqPath)
	if err != nil {
		api.logf(r, "handleBrowse: failed to list %s for path %s (provider %s): %v", req.ResourceType, reqPath, sourceConn.Provider, err)
		code := ErrListFailed
		if errors.Is(err, storage.ErrUnsupportedResourceType) {
			code = ErrInvalidResourceType
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"success":    false,
			"error_code": code,
		})
		return
	}

	var collections []storage.CloudResource
	for _, item := range items {
		if req.ResourceType == "files" || req.ResourceType == "calendars" || req.ResourceType == "contacts" || req.ResourceType == "mails" || item.IsDir {
			collections = append(collections, item)
		}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"items":   collections,
		"files":   collections,
	})
}

// mailFolderSize is the total size of the messages in one mail folder.
type mailFolderSize struct {
	Path      string `json:"path"`
	Role      string `json:"role,omitempty"`
	SizeBytes int64  `json:"size_bytes"`
}

// handleMailFolderSizes returns the size of every folder of the source mailbox,
// so that the browser can estimate how long a provider limit stretches a job.
func (api *migrationAPI) handleMailFolderSizes(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "mail-folder-sizes", connectRateLimit, connectRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	var req BrowseRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}
	conn, err := openRequestProviderWith[profileProvider](api.profiles, r, requestConnectionInput{
		ProfileID:       req.SourceProfileID,
		DefaultProvider: "nextcloud",
		NormalizeURL:    true,
		Provider:        req.SourceProvider,
		URL:             req.SourceURL,
		Username:        req.SourceUsername,
		Password:        req.SourcePassword,
	})
	if err != nil {
		writeRequestProviderBrowseErrorWith(w, r, api.logf, "handleMailFolderSizes: failed to load source profile", ErrSourceUrlInvalid, err)
		return
	}
	defer conn.Close()
	lister, canList := conn.Client.(storage.MailFolderLister)
	sizer, canMeasure := conn.Client.(storage.MailFolderSizer)
	if !storage.IsMailProvider(conn.Provider) || !canList || !canMeasure {
		writeError(w, http.StatusBadRequest, ErrInvalidResourceType)
		return
	}

	// Below the write timeout of the server, which would cut the answer off.
	ctx, cancel := context.WithTimeout(r.Context(), 50*time.Second)
	defer cancel()
	fail := func(step string, err error, fallback APIErrorCode) {
		api.logf(r, "handleMailFolderSizes: %s failed for provider %s: %v", step, conn.Provider, err)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": connectionErrorCode(err, fallback)})
	}
	if connected, err := conn.Client.Connect(ctx); !connected {
		fail("connection", err, ErrSourceConnectionFailed)
		return
	}
	folders, err := lister.ListMailFolders(ctx)
	if err != nil {
		fail("folder listing", err, ErrListFailed)
		return
	}
	result := make([]mailFolderSize, 0, len(folders))
	paths := make([]string, 0, len(folders))
	for _, folder := range folders {
		if !folder.NoSelect {
			result = append(result, mailFolderSize{Path: folder.Path, Role: folder.Role})
			paths = append(paths, folder.Path)
		}
	}
	sizes, err := sizer.MailFolderSizes(ctx, paths)
	if err != nil {
		fail("size query", err, ErrListFailed)
		return
	}
	for i := range result {
		result[i].SizeBytes = sizes[result[i].Path]
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "folders": result})
}

func (api *migrationAPI) handleMailFolders(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "mail-folders", connectRateLimit, connectRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	var req ConnectRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}

	sourceConn, err := openRequestProviderWith[profileProvider](api.profiles, r, requestConnectionInput{
		ProfileID:       req.SourceProfileID,
		DefaultProvider: "nextcloud",
		NormalizeURL:    true,
		Provider:        req.SourceProvider,
		URL:             req.SourceURL,
		Username:        req.SourceUsername,
		Password:        req.SourcePassword,
	})
	if err != nil {
		writeRequestProviderBrowseErrorWith(w, r, api.logf, "handleMailFolders: failed to load source profile", ErrSourceUrlInvalid, err)
		return
	}
	defer sourceConn.Close()
	if !storage.IsMailProvider(sourceConn.Provider) {
		writeError(w, http.StatusBadRequest, ErrInvalidResourceType)
		return
	}
	sourceLister, ok := sourceConn.Client.(storage.MailFolderLister)
	if !ok {
		writeError(w, http.StatusBadRequest, ErrInvalidResourceType)
		return
	}

	targetConn, err := openRequestProviderWith[profileProvider](api.profiles, r, requestConnectionInput{
		ProfileID:       req.TargetProfileID,
		DefaultProvider: "nextcloud",
		NormalizeURL:    true,
		Provider:        req.TargetProvider,
		URL:             req.TargetURL,
		Username:        req.TargetUsername,
		Password:        req.TargetPassword,
	})
	if err != nil {
		writeRequestProviderBrowseErrorWith(w, r, api.logf, "handleMailFolders: failed to load target profile", ErrTargetUrlInvalid, err)
		return
	}
	defer targetConn.Close()
	if !storage.IsMailProvider(targetConn.Provider) {
		writeError(w, http.StatusBadRequest, ErrInvalidResourceType)
		return
	}
	targetLister, ok := targetConn.Client.(storage.MailFolderLister)
	if !ok {
		writeError(w, http.StatusBadRequest, ErrInvalidResourceType)
		return
	}

	srcCtx, srcCancel := context.WithTimeout(r.Context(), 20*time.Second)
	srcOK, err := sourceConn.Client.Connect(srcCtx)
	srcCancel()
	if !srcOK {
		api.logf(r, "handleMailFolders: source connection failed for provider %s: %v", sourceConn.Provider, err)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": connectionErrorCode(err, ErrSourceConnectionFailed)})
		return
	}

	tgtCtx, tgtCancel := context.WithTimeout(r.Context(), 20*time.Second)
	tgtOK, err := targetConn.Client.Connect(tgtCtx)
	tgtCancel()
	if !tgtOK {
		api.logf(r, "handleMailFolders: target connection failed for provider %s: %v", targetConn.Provider, err)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": connectionErrorCode(err, ErrTargetConnectionFailed)})
		return
	}

	listCtx, listCancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer listCancel()
	sourceFolders, err := sourceLister.ListMailFolders(listCtx)
	if err != nil {
		api.logf(r, "handleMailFolders: failed to list source mail folders (provider %s): %v", sourceConn.Provider, err)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": connectionErrorCode(err, ErrListFailed)})
		return
	}
	targetFolders, err := targetLister.ListMailFolders(listCtx)
	if err != nil {
		api.logf(r, "handleMailFolders: failed to list target mail folders (provider %s): %v", targetConn.Provider, err)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": connectionErrorCode(err, ErrListFailed)})
		return
	}

	defaultMapping, defaultSelected := storage.BuildDefaultMailFolderMapping(sourceFolders, targetFolders)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success":          true,
		"source_folders":   sourceFolders,
		"target_folders":   targetFolders,
		"default_mapping":  defaultMapping,
		"default_selected": defaultSelected,
	})
}

type TargetBrowseRequest struct {
	TargetURL       string `json:"target_url"`
	TargetUsername  string `json:"target_username"`
	TargetPassword  string `json:"target_password"`
	TargetProvider  string `json:"target_provider"`
	TargetProfileID string `json:"target_profile_id"`
	Path            string `json:"path"`
}

func (api *migrationAPI) handleTargetBrowse(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "target-browse", connectRateLimit, connectRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	var req TargetBrowseRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}

	targetConn, err := openRequestProviderWith[migrationBrowser](api.profiles, r, requestConnectionInput{
		ProfileID:       req.TargetProfileID,
		DefaultProvider: "nextcloud",
		NormalizeURL:    true,
		Provider:        req.TargetProvider,
		URL:             req.TargetURL,
		Username:        req.TargetUsername,
		Password:        req.TargetPassword,
	})
	if err != nil {
		writeRequestProviderBrowseErrorWith(w, r, api.logf, "handleTargetBrowse: failed to load target profile", ErrTargetUrlInvalid, err)
		return
	}
	defer targetConn.Close()
	targetClient := targetConn.Client

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	ok, err := targetClient.Connect(ctx)
	if !ok {
		api.logf(r, "handleTargetBrowse: connection failed for provider %s: %v", targetConn.Provider, err)
		if errors.Is(err, storage.ErrMegaMFARequired) {
			writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": ErrMegaMFAUnsupported})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": ErrTargetConnectionFailed})
		return
	}

	reqPath := req.Path
	if reqPath == "" {
		reqPath = "/"
	}

	files, err := targetClient.GetDirectoryListing(ctx, "files", reqPath)
	if err != nil {
		api.logf(r, "handleTargetBrowse: failed to list target files for path %s (provider %s): %v", reqPath, targetConn.Provider, err)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": ErrListFailed})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"files":   files,
	})
}

type TargetMkdirRequest struct {
	TargetURL       string `json:"target_url"`
	TargetUsername  string `json:"target_username"`
	TargetPassword  string `json:"target_password"`
	TargetProvider  string `json:"target_provider"`
	TargetProfileID string `json:"target_profile_id"`
	Path            string `json:"path"`
}

func (api *migrationAPI) handleTargetMkdir(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "target-mkdir", connectRateLimit, connectRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	var req TargetMkdirRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}

	if req.Path == "" || req.Path == "/" {
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": ErrFolderPathInvalid})
		return
	}

	targetConn, err := openRequestProviderWith[migrationDirectoryCreator](api.profiles, r, requestConnectionInput{
		ProfileID:       req.TargetProfileID,
		DefaultProvider: "nextcloud",
		NormalizeURL:    true,
		Provider:        req.TargetProvider,
		URL:             req.TargetURL,
		Username:        req.TargetUsername,
		Password:        req.TargetPassword,
	})
	if err != nil {
		writeRequestProviderBrowseErrorWith(w, r, api.logf, "handleTargetMkdir: failed to load target profile", ErrTargetUrlInvalid, err)
		return
	}
	defer targetConn.Close()
	targetClient := targetConn.Client

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	ok, err := targetClient.Connect(ctx)
	if !ok {
		api.logf(r, "handleTargetMkdir: connection failed for provider %s: %v", targetConn.Provider, err)
		if errors.Is(err, storage.ErrMegaMFARequired) {
			writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": ErrMegaMFAUnsupported})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": ErrTargetConnectionFailed})
		return
	}

	err = targetClient.CreateDirectory(ctx, "files", req.Path)
	if err != nil {
		api.logf(r, "handleTargetMkdir: CreateDirectory(%s) failed: %v", req.Path, err)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": ErrFolderCreateFailed})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
	})
}

func (api *migrationAPI) handlePause(w http.ResponseWriter, r *http.Request) {
	owned, userID, ok := api.requireOwnedMigration(w, r)
	if !ok {
		return
	}
	id := owned.ID

	// The allowed source state is enforced by the UPDATE itself: a worker can
	// finish the migration between any earlier read and this write.
	applied, err := api.store.TransitionMigration(r.Context(), id, db.MigrationEventPause, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !applied {
		writeError(w, http.StatusConflict, ErrMigrationInvalidState)
		return
	}

	api.writeAudit(r, db.AuditMigrationPaused, id, userID, nil)
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (api *migrationAPI) handleResume(w http.ResponseWriter, r *http.Request) {
	mig, userID, ok := api.requireOwnedMigration(w, r)
	if !ok {
		return
	}
	id := mig.ID

	// The status guard is part of the UPDATE, so a state read here could go stale.
	resumed, needsDiscovery, err := api.store.ResumeMigration(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !resumed {
		writeError(w, http.StatusConflict, ErrMigrationInvalidState)
		return
	}
	if needsDiscovery && api.startIndexer != nil {
		go api.startIndexer(api.backgroundCtx, id)
	}

	api.writeAudit(r, db.AuditMigrationResumed, id, userID, nil)
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (api *migrationAPI) handleRetryFailed(w http.ResponseWriter, r *http.Request) {
	mig, _, ok := api.requireOwnedMigration(w, r)
	if !ok {
		return
	}
	id := mig.ID

	// The status guard is part of the SQL, so a state read here could go stale.
	count, err := api.store.ResetFailedTasksForRetry(r.Context(), id)
	if errors.Is(err, db.ErrMigrationNotRetryable) {
		writeError(w, http.StatusConflict, ErrMigrationInvalidState)
		return
	}
	if errors.Is(err, db.ErrTooManyActiveMigrations) {
		writeError(w, http.StatusConflict, ErrTooManyActiveMigrations)
		return
	}
	if err != nil {
		api.logf(r, "Error resetting failed tasks for retry: %v", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "retried": count})
}

func (api *migrationAPI) handleReindex(w http.ResponseWriter, r *http.Request) {
	mig, _, ok := api.requireOwnedMigration(w, r)
	if !ok {
		return
	}
	id := mig.ID

	// The status guard is part of the SQL, so a state read here could go stale.
	if err := api.store.ResetMigrationForReindex(r.Context(), id); err != nil {
		if errors.Is(err, db.ErrMigrationNotFailed) {
			writeError(w, http.StatusConflict, ErrMigrationInvalidState)
			return
		}
		if errors.Is(err, db.ErrTooManyActiveMigrations) {
			writeError(w, http.StatusConflict, ErrTooManyActiveMigrations)
			return
		}
		api.logf(r, "Reindex error for migration %s: %v", id, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	if api.startIndexer != nil {
		go api.startIndexer(api.backgroundCtx, id)
	}

	api.infof(r, "Migration %s re-index triggered", id)
	writeJSON(w, http.StatusAccepted, map[string]interface{}{"success": true, "migration_id": id})
}

func (api *migrationAPI) handleCatchUp(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "migration-sync-mutation", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	mig, userID, ok := api.requireOwnedMigration(w, r)
	if !ok {
		return
	}
	id := mig.ID

	// The status and mail-selection guard is part of the SQL UPDATE, so a
	// preceding read can never race with an active run or another catch-up.
	if err := api.store.StartMigrationCatchUp(r.Context(), id); err != nil {
		if errors.Is(err, db.ErrMigrationNotCatchUpEligible) {
			writeError(w, http.StatusConflict, ErrMigrationInvalidState)
			return
		}
		if errors.Is(err, db.ErrTooManyActiveMigrations) {
			writeError(w, http.StatusConflict, ErrTooManyActiveMigrations)
			return
		}
		api.logf(r, "Catch-up error for migration %s: %v", id, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	if api.startIndexer != nil {
		go api.startIndexer(api.backgroundCtx, id)
	}

	api.writeAudit(r, db.AuditMigrationStarted, id, userID, map[string]interface{}{"catch_up": true})
	api.infof(r, "Migration %s catch-up run triggered", id)
	writeJSON(w, http.StatusAccepted, map[string]interface{}{"success": true, "migration_id": id})
}

func (api *migrationAPI) handleCancel(w http.ResponseWriter, r *http.Request) {
	owned, userID, ok := api.requireOwnedMigration(w, r)
	if !ok {
		return
	}
	id := owned.ID

	applied, err := api.store.TransitionMigration(r.Context(), id, db.MigrationEventCancel, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if !applied {
		writeError(w, http.StatusConflict, ErrMigrationInvalidState)
		return
	}

	err = api.store.CancelPendingTasks(id)
	if err != nil {
		api.logf(r, "Warning: failed to cancel pending tasks for migration %s: %v", id, err)
	}

	if api.publishCancelEvent != nil {
		if err := api.publishCancelEvent(r.Context(), id); err != nil {
			api.logf(r, "Warning: failed to publish cancel event for migration %s: %v — in-flight tasks will be aborted via DB status check", id, err)
		}
	}

	api.writeAudit(r, db.AuditMigrationCancelled, id, userID, nil)
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

type BandwidthRequest struct {
	LimitMbps int `json:"limit_mbps"`
}

type ThreadsRequest struct {
	Threads int `json:"threads"`
}

func (api *migrationAPI) handleSetThreads(w http.ResponseWriter, r *http.Request) {
	owned, _, ok := api.requireOwnedMigration(w, r)
	if !ok {
		return
	}
	id := owned.ID

	var req ThreadsRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}

	threads := req.Threads
	if err := jobrules.CheckThreads(threads); err != nil {
		writeJobRuleError(w, err)
		return
	}

	if err := api.store.UpdateMigrationThreads(id, threads); err != nil {
		api.logf(r, "Error updating threads for migration %s: %v", id, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (api *migrationAPI) handleSetBandwidth(w http.ResponseWriter, r *http.Request) {
	mig, _, ok := api.requireOwnedMigration(w, r)
	if !ok {
		return
	}
	id := mig.ID

	var req BandwidthRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}

	if err := jobrules.CheckBandwidth(req.LimitMbps); err != nil {
		writeJobRuleError(w, err)
		return
	}

	if err := api.store.UpdateMigrationBandwidthLimit(id, req.LimitMbps); err != nil {
		api.logf(r, "Error updating bandwidth limit for migration %s: %v", id, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	// mig was loaded before the update above; it only decides whether to
	// broadcast the new limit to workers and gates no state change.
	switch mig.Status {
	case "COMPLETED", "COMPLETED_WITH_ERRORS", "FAILED", "CANCELLED":
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
		return
	}

	if api.publishBandwidthChange != nil {
		if err := api.publishBandwidthChange(r.Context(), queue.BandwidthEvent{
			MigrationID:        id,
			BandwidthLimitMbps: req.LimitMbps,
		}); err != nil {
			api.logf(r, "Warning: failed to publish bandwidth change for migration %s: %v", id, err)
		}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

type ConnectRequest struct {
	SourceURL             string `json:"source_url"`
	SourceUsername        string `json:"source_username"`
	SourcePassword        string `json:"source_password"`
	SourceRefreshToken    string `json:"source_refresh_token"`
	SourceTokenExpiresIn  int    `json:"source_token_expires_in"`
	TargetURL             string `json:"target_url"`
	TargetUsername        string `json:"target_username"`
	TargetPassword        string `json:"target_password"`
	TargetRefreshToken    string `json:"target_refresh_token"`
	TargetTokenExpiresIn  int    `json:"target_token_expires_in"`
	SourceProvider        string `json:"source_provider"`
	TargetProvider        string `json:"target_provider"`
	SourcePickerSessionID string `json:"source_picker_session_id"`
	Path                  string `json:"path"`
	ResourceType          string `json:"resource_type"`
	SourceProfileID       string `json:"source_profile_id"`
	TargetProfileID       string `json:"target_profile_id"`
	Role                  string `json:"role"`
}

// handleConnectTest verifies a single-side connection (source or target).
// It reuses ConnectRequest but ignores Path, ResourceType,
// TargetProfileID, TargetProvider, and target credential fields
// when role="source" (and vice-versa for role="target").
func (api *migrationAPI) handleConnectTest(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "connect-test", connectTestRateLimit, connectTestRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	var req ConnectRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}

	role := req.Role
	if role != "source" && role != "target" {
		writeError(w, http.StatusBadRequest, ErrInvalidBody)
		return
	}

	var provider, url, username, password, refreshToken, profileID string
	if role == "source" {
		provider = req.SourceProvider
		url = req.SourceURL
		username = req.SourceUsername
		password = req.SourcePassword
		refreshToken = req.SourceRefreshToken
		profileID = req.SourceProfileID
	} else {
		provider = req.TargetProvider
		url = req.TargetURL
		username = req.TargetUsername
		password = req.TargetPassword
		refreshToken = req.TargetRefreshToken
		profileID = req.TargetProfileID
	}

	conn, err := openRequestProviderWith[profileProvider](api.profiles, r, requestConnectionInput{
		ProfileID:       profileID,
		DefaultProvider: "nextcloud",
		NormalizeURL:    true,
		Provider:        provider,
		URL:             url,
		Username:        username,
		Password:        password,
		RefreshToken:    refreshToken,
	})
	if err != nil {
		if errors.Is(err, errProfileInvalidProvider) {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"success": false, "error_code": ErrProviderUnsupported})
			return
		}
		if errors.Is(err, errProfileProvider) {
			code := ErrSourceUrlInvalid
			if role == "target" {
				code = ErrTargetUrlInvalid
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": string(code)})
			return
		}
		api.logf(r, "handleConnectTest: failed to load %s profile: %v", role, err)
		writeError(w, http.StatusNotFound, ErrProfileNotFound)
		return
	}
	defer conn.Close()
	client := conn.Client
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	ok, err := client.Connect(ctx)
	if !ok {
		api.logf(r, "handleConnectTest: %s connection failed for provider %s: %v", role, conn.Provider, err)
		fallback := ErrSourceConnectionFailed
		if role == "target" {
			fallback = ErrTargetConnectionFailed
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": connectionErrorCode(err, fallback)})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (api *migrationAPI) handleConnect(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "connect", connectRateLimit, connectRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	var req ConnectRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}

	if req.ResourceType == "" {
		req.ResourceType = "files"
	}

	sourceConn, err := openRequestProviderWith[migrationBrowser](api.profiles, r, requestConnectionInput{
		ProfileID:       req.SourceProfileID,
		DefaultProvider: "nextcloud",
		NormalizeURL:    true,
		Provider:        req.SourceProvider,
		URL:             req.SourceURL,
		Username:        req.SourceUsername,
		Password:        req.SourcePassword,
		RefreshToken:    req.SourceRefreshToken,
	})
	if err != nil {
		if errors.Is(err, errProfileInvalidProvider) {
			writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": ErrProviderUnsupported})
			return
		}
		if errors.Is(err, errProfileProvider) {
			writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": ErrSourceUrlInvalid})
			return
		}
		api.logf(r, "handleConnect: failed to load source profile: %v", err)
		writeError(w, http.StatusNotFound, ErrProfileNotFound)
		return
	}
	defer sourceConn.Close()
	sourceClient := sourceConn.Client

	targetConn, err := openRequestProviderWith[profileProvider](api.profiles, r, requestConnectionInput{
		ProfileID:       req.TargetProfileID,
		DefaultProvider: "nextcloud",
		NormalizeURL:    true,
		Provider:        req.TargetProvider,
		URL:             req.TargetURL,
		Username:        req.TargetUsername,
		Password:        req.TargetPassword,
		RefreshToken:    req.TargetRefreshToken,
	})
	if err != nil {
		if errors.Is(err, errProfileInvalidProvider) {
			writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": ErrProviderUnsupported})
			return
		}
		if errors.Is(err, errProfileProvider) {
			writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": ErrTargetUrlInvalid})
			return
		}
		api.logf(r, "handleConnect: failed to load target profile: %v", err)
		writeError(w, http.StatusNotFound, ErrProfileNotFound)
		return
	}
	defer targetConn.Close()
	targetClient := targetConn.Client

	// A mailbox can also be exported or backed up to file storage, but files
	// cannot go into a mailbox.
	mailSource := storage.IsMailProvider(sourceConn.Provider)
	if (!mailSource && storage.IsMailProvider(targetConn.Provider)) ||
		(mailSource && !storage.ProviderSupportsMailMigrationTarget(targetConn.Provider)) {
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": ErrInvalidResourceType})
		return
	}
	if mailSource && (req.ResourceType == "" || req.ResourceType == "files") {
		req.ResourceType = "mails"
	}

	srcCtx, srcCancel := context.WithTimeout(r.Context(), 15*time.Second)
	sourceOK, err := sourceClient.Connect(srcCtx)
	srcCancel()
	if !sourceOK {
		api.logf(r, "handleConnect: source connection failed for provider %s: %v", sourceConn.Provider, err)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": connectionErrorCode(err, ErrSourceConnectionFailed)})
		return
	}

	tgtCtx, tgtCancel := context.WithTimeout(r.Context(), 15*time.Second)
	targetOK, err := targetClient.Connect(tgtCtx)
	tgtCancel()
	if !targetOK {
		api.logf(r, "handleConnect: target connection failed for provider %s: %v", targetConn.Provider, err)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": connectionErrorCode(err, ErrTargetConnectionFailed)})
		return
	}

	reqPath := req.Path
	if reqPath == "" {
		reqPath = "/"
	}
	listCtx, listCancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer listCancel()
	files, err := sourceClient.GetDirectoryListing(listCtx, req.ResourceType, reqPath)
	if err != nil {
		api.logf(r, "handleConnect: failed to list source files for path %s (provider %s): %v", reqPath, sourceConn.Provider, err)
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": false, "error_code": ErrListFailed})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"files":   files,
	})
}

type StartRequest struct {
	ConnectRequest
	ConflictStrategy   string            `json:"conflict_strategy"`
	Paths              []string          `json:"paths"`
	Calendars          []string          `json:"calendars"`
	Contacts           []string          `json:"contacts"`
	Mails              []string          `json:"mails"`
	MailFolderMapping  map[string]string `json:"mail_folder_mapping"`
	TargetDir          string            `json:"target_dir"`
	Threads            int               `json:"threads"`
	ScheduledTime      string            `json:"scheduled_time"`
	BandwidthLimitMbps int               `json:"bandwidth_limit_mbps"`
}

func (api *migrationAPI) handleStart(w http.ResponseWriter, r *http.Request) {
	if !api.allowRateLimit(r, "migration-sync-mutation", jobMutationRateLimit, jobMutationRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	var req StartRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}

	userID := auth.GetUserIDFromContext(r.Context())
	src, err := api.profiles.SnapshotRequest(r.Context(), userID, requestConnectionInput{
		ProfileID:       req.SourceProfileID,
		DefaultProvider: "nextcloud",
		NormalizeURL:    true,
		Provider:        req.SourceProvider,
		URL:             req.SourceURL,
		Username:        req.SourceUsername,
		Password:        req.SourcePassword,
		RefreshToken:    req.SourceRefreshToken,
		TokenExpiresIn:  req.SourceTokenExpiresIn,
	})
	if err != nil {
		writeRequestSnapshotErrorWith(w, r, api.logf, "handleStart: failed to load source profile", err)
		return
	}

	tgt, err := api.profiles.SnapshotRequest(r.Context(), userID, requestConnectionInput{
		ProfileID:       req.TargetProfileID,
		DefaultProvider: "nextcloud",
		NormalizeURL:    true,
		Provider:        req.TargetProvider,
		URL:             req.TargetURL,
		Username:        req.TargetUsername,
		Password:        req.TargetPassword,
		RefreshToken:    req.TargetRefreshToken,
		TokenExpiresIn:  req.TargetTokenExpiresIn,
	})
	if err != nil {
		writeRequestSnapshotErrorWith(w, r, api.logf, "handleStart: failed to load target profile", err)
		return
	}

	rules, scheduledAt, err := jobrules.NewMigration(jobrules.Migration{
		Source:             jobrules.Endpoint{Provider: src.Provider, URL: src.URL, HasRefreshToken: src.HasRefreshToken},
		Target:             jobrules.Endpoint{Provider: tgt.Provider, URL: tgt.URL, HasRefreshToken: tgt.HasRefreshToken},
		Paths:              req.Paths,
		Calendars:          req.Calendars,
		Contacts:           req.Contacts,
		Mails:              req.Mails,
		MailFolderMapping:  req.MailFolderMapping,
		ConflictStrategy:   req.ConflictStrategy,
		TargetDir:          req.TargetDir,
		Threads:            req.Threads,
		BandwidthLimitMbps: req.BandwidthLimitMbps,
		ScheduledTime:      req.ScheduledTime,
	}, time.Now())
	if err != nil {
		writeJobRuleError(w, err)
		return
	}
	scheduled := !scheduledAt.IsZero()

	if err := storage.ValidateProviderURL(src.Provider, src.URL); err != nil {
		writeError(w, http.StatusBadRequest, providerURLErrorCode(err, ErrSourceUrlInvalid))
		return
	}
	if err := storage.ValidateProviderURL(tgt.Provider, tgt.URL); err != nil {
		writeError(w, http.StatusBadRequest, providerURLErrorCode(err, ErrTargetUrlInvalid))
		return
	}

	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}

	active, err := api.store.CountActiveMigrationsForUser(userID)
	if err != nil {
		api.logf(r, "handleStart: failed to count active migrations for user %s: %v\n", userID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if active >= maxActiveMigrations {
		writeError(w, http.StatusConflict, ErrTooManyActiveMigrations)
		return
	}

	initialStatus := "INDEXING"
	if scheduled {
		initialStatus = "SCHEDULED"
	}

	m := &db.Migration{
		UserID:                       sql.NullString{String: userID, Valid: userID != ""},
		SourceProfileID:              src.ProfileID,
		TargetProfileID:              tgt.ProfileID,
		SourceURL:                    src.URL,
		SourceUsername:               src.Username,
		SourcePasswordEncrypted:      src.Creds.PasswordEncrypted,
		SourceRefreshTokenEncrypted:  src.Creds.RefreshTokenEncrypted,
		SourceTokenExpiresAt:         src.TokenExpiresAt,
		SourceMegaSessionIDEncrypted: src.Creds.MegaSessionIDEncrypted,
		SourceMegaMasterKeyEncrypted: src.Creds.MegaMasterKeyEncrypted,
		TargetURL:                    tgt.URL,
		TargetUsername:               tgt.Username,
		TargetPasswordEncrypted:      tgt.Creds.PasswordEncrypted,
		TargetRefreshTokenEncrypted:  tgt.Creds.RefreshTokenEncrypted,
		TargetTokenExpiresAt:         tgt.TokenExpiresAt,
		TargetMegaSessionIDEncrypted: tgt.Creds.MegaSessionIDEncrypted,
		TargetMegaMasterKeyEncrypted: tgt.Creds.MegaMasterKeyEncrypted,
		SourceProvider:               src.Provider,
		TargetProvider:               tgt.Provider,
		Status:                       initialStatus,
		ConflictStrategy:             rules.ConflictStrategy,
		TargetDir:                    rules.TargetDir,
		SelectedPaths:                db.StringArray(rules.Paths),
		SelectedCalendars:            db.StringArray(rules.Calendars),
		SelectedContacts:             db.StringArray(rules.Contacts),
		SelectedMails:                db.StringArray(rules.Mails),
		MailFolderMapping:            db.StringMap(rules.MailFolderMapping),
		Threads:                      rules.Threads,
		BandwidthLimitMbps:           rules.BandwidthLimitMbps,
		PickerSessionID:              req.SourcePickerSessionID,
	}

	var migrationID string
	if scheduled {
		schedule := &db.Schedule{
			UserID:    userID,
			TaskType:  "migration",
			RunAt:     sql.NullTime{Time: scheduledAt, Valid: true},
			NextRunAt: sql.NullTime{Time: scheduledAt, Valid: true},
			IsActive:  true,
		}
		migrationID, err = api.store.CreateMigrationAndSchedule(m, schedule)
	} else {
		migrationID, err = api.store.CreateMigrationWithinLimit(r.Context(), m)
	}
	if errors.Is(err, db.ErrTooManyActiveMigrations) {
		writeError(w, http.StatusConflict, ErrTooManyActiveMigrations)
		return
	}
	if err != nil {
		api.logf(r, "Start migration error: failed to create migration or schedule: %v\n", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	api.writeAudit(r, db.AuditMigrationCreated, migrationID, userID, map[string]interface{}{
		"source_provider": m.SourceProvider,
		"target_provider": m.TargetProvider,
		"scheduled":       scheduled,
	})

	if scheduled {
		api.infof(r, "Migration %s scheduled for %s", migrationID, scheduledAt.Format(time.RFC3339))

		writeJSON(w, http.StatusAccepted, map[string]interface{}{
			"success":        true,
			"migration_id":   migrationID,
			"scheduled":      true,
			"scheduled_time": scheduledAt.Format(time.RFC3339),
		})
		return
	}

	if api.startIndexer != nil {
		go api.startIndexer(api.backgroundCtx, migrationID)
	}

	writeJSON(w, http.StatusAccepted, map[string]interface{}{
		"success":      true,
		"migration_id": migrationID,
	})
}

func (api *migrationAPI) handleListMigrations(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	list, err := api.store.GetMigrationsForUserContext(r.Context(), userID)
	if err != nil {
		api.logf(r, "Error listing migrations for user %s: %v\n", userID, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (api *migrationAPI) handleMigrationStream(w http.ResponseWriter, r *http.Request) {
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	if !api.acquireMigrationStream(w, r, userID) {
		return
	}
	defer api.releaseMigrationStream(userID)

	servePollingStream(w, r, api.logf, pollingStream{
		event:            "migrations",
		interval:         3 * time.Second,
		retryFailedLoads: true,
		load: func(ctx context.Context) (any, bool, error) {
			list, err := api.store.GetMigrationsForUserContext(ctx, userID)
			return list, false, err
		},
	})
}

func (api *migrationAPI) handleDeleteMigration(w http.ResponseWriter, r *http.Request) {
	owned, userID, ok := api.requireOwnedMigrationStrict(w, r)
	if !ok {
		return
	}
	id := owned.ID

	// A worker can already have loaded this migration and be streaming a file.
	// Mark it cancelled and broadcast before deleting its rows so active workers
	// cancel their request contexts instead of continuing against deleted tasks.
	// A migration that already finished (or was already cancelled) has nothing
	// left to cancel but must still be deletable, so a transition that does not
	// apply is not an error here.
	cancelled, err := api.store.TransitionMigration(r.Context(), id, db.MigrationEventCancel, nil)
	if err != nil {
		api.logf(r, "Error cancelling migration %s before deletion: %v\n", id, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if err := api.store.CancelPendingTasks(id); err != nil {
		// Once the migration row is removed, workers cannot observe its CANCELLED
		// status. Do not delete until all not-yet-running tasks are cancelled.
		api.logf(r, "Failed to cancel pending tasks for migration %s before deletion: %v", id, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if cancelled {
		api.writeAudit(r, db.AuditMigrationCancelled, id, userID, map[string]interface{}{"reason": "deletion"})
	}
	if api.publishCancelEvent == nil {
		api.logf(r, "Failed to publish cancel event for migration %s before deletion: publisher unavailable", id)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	if err := api.publishCancelEvent(r.Context(), id); err != nil {
		// Do not remove the cancellation state while a worker may still be
		// streaming. Retrying the delete will publish a fresh cancellation event.
		api.logf(r, "Failed to publish cancel event for migration %s before deletion: %v", id, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	if err := api.store.DeleteMigrationCascade(id); err != nil {
		api.logf(r, "Error deleting migration %s: %v\n", id, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	if err := api.schedules.DeleteSchedulesForTask("migration", id); err != nil {
		api.logf(r, "Warning: failed to delete schedules for migration %s: %v\n", id, err)
	}

	api.writeAudit(r, db.AuditMigrationDeleted, id, userID, nil)
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (api *migrationAPI) loadOwnedMigration(w http.ResponseWriter, r *http.Request, errorLabel string) (*db.Migration, bool) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, ErrMigrationIdMissing)
		return nil, false
	}

	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return nil, false
	}

	return api.lookupOwnedMigrationDetail(w, r, id, userID, errorLabel)
}

func (api *migrationAPI) handleGetStatus(w http.ResponseWriter, r *http.Request) {
	mig, ok := api.loadOwnedMigration(w, r, "Error fetching migration")
	if !ok {
		return
	}

	payload := api.migrationDetailPayload(r.Context(), mig)
	writeJSON(w, http.StatusOK, payload)
}

func (api *migrationAPI) handleDownloadReport(w http.ResponseWriter, r *http.Request) {
	mig, ok := api.loadOwnedMigration(w, r, "Error fetching migration for report")
	if !ok {
		return
	}
	id := mig.ID

	tasks, err := api.store.GetFailedTasksForReport(id)
	if err != nil {
		api.logf(r, "Download report error: failed to get report: %v\n", err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=migration_report_%s.csv", id))

	writer := csv.NewWriter(w)
	defer writer.Flush()

	isMail := storage.IsMailProvider(mig.SourceProvider)
	if isMail {
		folderReport, folderErr := api.store.GetMigrationMailFolderReportContext(r.Context(), id)
		if folderErr != nil {
			api.logf(r, "Download report error: failed to get mail folder report: %v\n", folderErr)
		} else if len(folderReport) > 0 {
			_ = writer.Write([]string{"Folder", "Found", "Transferred", "Skipped", "Failed"})
			for _, row := range folderReport {
				_ = writer.Write([]string{
					csvCell(row.Folder),
					fmt.Sprintf("%d", row.Found),
					fmt.Sprintf("%d", row.Transferred),
					fmt.Sprintf("%d", row.Skipped),
					fmt.Sprintf("%d", row.Failed),
				})
			}
		}
	}

	indexErrs, indexErr := api.store.GetIndexingErrorsForReport(id)
	if indexErr != nil {
		api.logf(r, "Download report error: failed to get indexing errors: %v\n", indexErr)
	}

	if isMail && len(tasks) == 0 && len(indexErrs) == 0 {
		return
	}
	if isMail {
		_ = writer.Write([]string{})
	}

	if isMail {
		_ = writer.Write([]string{"Folder", "Subject", "Size (Bytes)", "Retries", "Error Message"})
	} else {
		_ = writer.Write([]string{"File Path", "Size (Bytes)", "Retries", "WebDAV Error Message"})
	}

	for _, task := range tasks {
		errMsg := ""
		if task.ErrorMessage.Valid {
			errMsg = task.ErrorMessage.String
		}
		if isMail {
			folder, subject := failedMailIdentity(task)
			_ = writer.Write([]string{
				csvCell(folder),
				csvCell(subject),
				fmt.Sprintf("%d", task.FileSize),
				fmt.Sprintf("%d", task.Attempts),
				csvCell(errMsg),
			})
			continue
		}
		displayPath := task.ResolvedTargetPath
		if displayPath == "" {
			displayPath = processor.ResolveTargetPath(task.ResourceType, task.FilePath, task.Metadata, mig.TargetDir, mig.SourceProvider, mig.TargetProvider)
		}
		_ = writer.Write([]string{
			csvCell(displayPath),
			fmt.Sprintf("%d", task.FileSize),
			fmt.Sprintf("%d", task.Attempts),
			csvCell(errMsg),
		})
	}

	if indexErr == nil {
		for _, ie := range indexErrs {
			row := []string{csvCell(ie.Path)}
			if isMail {
				row = append(row, "")
			}
			_ = writer.Write(append(row, "0", "", csvCell(fmt.Sprintf("[indexing/%s] %s", ie.ResourceType, ie.ErrorMessage))))
		}
	}
}

// failedMailIdentity returns the source folder and the subject of a mail task. The
// path of the task only contains the numbers that identify the message.
func failedMailIdentity(task db.Task) (folder, subject string) {
	var meta storage.FileMetadata
	_ = json.Unmarshal(task.Metadata, &meta)
	folder = meta.CustomProps["imap_folder"]
	if folder == "" {
		folder = task.FilePath
	}
	return folder, meta.CustomProps["mail_subject"]
}

func parseErrorListPagination(r *http.Request) (int, int) {
	limit, offset := 20, 0
	if value, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && value > 0 {
		limit = min(value, 100)
	}
	// Offset zero is valid; negative offsets keep the safe default of zero.
	if value, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && value >= 0 {
		offset = value
	}
	return limit, offset
}

func sanitizeErrorListItems(items []db.ErrorListItem) {
	for i := range items {
		items[i].ErrorMessage = sanitize.SanitizeError(items[i].ErrorMessage)
	}
}

func (api *migrationAPI) handleMigrationErrors(w http.ResponseWriter, r *http.Request) {
	mig, _, ok := api.requireOwnedMigrationStrict(w, r)
	if !ok {
		return
	}
	id := mig.ID
	limit, offset := parseErrorListPagination(r)
	items, total, err := api.store.GetMigrationErrorsContext(r.Context(), id, limit, offset)
	if err != nil {
		api.logf(r, "Error fetching migration %s errors: %v", id, err)
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	for i := range items {
		if items[i].Kind == "transfer" && items[i].ResourceType == "files" {
			items[i].Path = processor.ResolveTargetPath(items[i].ResourceType, items[i].Path, items[i].Metadata, mig.TargetDir, mig.SourceProvider, mig.TargetProvider)
		}
	}
	sanitizeErrorListItems(items)
	writeJSON(w, http.StatusOK, map[string]interface{}{"errors": items, "total": total, "limit": limit, "offset": offset})
}

// migrationDetailPayload is the canonical, sanitized live migration payload
// shared by the detail API and its SSE stream.
func (api *migrationAPI) migrationDetailPayload(ctx context.Context, mig *db.Migration) map[string]interface{} {
	activeFiles, err := api.store.GetActiveTaskPaths(ctx, mig.ID)
	if err != nil {
		api.logfContext(ctx, "Migration detail active paths error for %s: %v", mig.ID, err)
		activeFiles = nil
	}
	if mig.Status == "VERIFYING" && len(activeFiles) == 0 {
		verifyingFiles, vErr := api.store.GetVerifyingTaskPaths(ctx, mig.ID)
		if vErr == nil && len(verifyingFiles) > 0 {
			activeFiles = verifyingFiles
		}
	}
	activeFile := ""
	if len(activeFiles) > 0 {
		activeFile = activeFiles[0]
	}

	payload := map[string]interface{}{
		"id":                   mig.ID,
		"status":               mig.Status,
		"allowed_actions":      db.AllowedMigrationActionsFor(*mig),
		"source_provider":      mig.SourceProvider,
		"source_url":           mig.SourceURL,
		"target_provider":      mig.TargetProvider,
		"target_url":           mig.TargetURL,
		"target_dir":           mig.TargetDir,
		"selected_paths":       mig.SelectedPaths,
		"selected_calendars":   mig.SelectedCalendars,
		"selected_contacts":    mig.SelectedContacts,
		"selected_mails":       mig.SelectedMails,
		"created_at":           mig.CreatedAt,
		"total_files":          mig.TotalFiles,
		"total_bytes":          mig.TotalBytes,
		"processed_files":      mig.ProcessedFiles,
		"processed_bytes":      mig.ProcessedBytes,
		"live_bytes":           mig.LiveBytes,
		"skipped_files":        mig.SkippedFiles,
		"failed_files":         mig.FailedFiles,
		"verified_files":       mig.VerifiedFiles,
		"error_message":        "",
		"active_file":          activeFile,
		"active_files":         activeFiles,
		"threads":              mig.Threads,
		"bandwidth_limit_mbps": mig.BandwidthLimitMbps,
		"resume_after":         nil,
	}
	if mig.ResumeAfter.Valid {
		payload["resume_after"] = mig.ResumeAfter.Time.UTC()
	}
	if until := mig.CatchUpAvailableUntil(); until != nil {
		payload["catch_up_available_until"] = until
	}
	if mig.ErrorMessage.Valid {
		payload["error_message"] = sanitize.SanitizeError(mig.ErrorMessage.String)
	}

	stats, err := api.store.GetMigrationResourceStats(mig.ID)
	if err != nil {
		api.logfContext(ctx, "Migration detail resource stats error for %s: %v", mig.ID, err)
	} else {
		payload["resource_stats"] = stats
	}

	if storage.IsMailProvider(mig.SourceProvider) || (stats != nil && stats.Mails.Total > 0) {
		folderReport, folderErr := api.store.GetMigrationMailFolderReportContext(ctx, mig.ID)
		if folderErr != nil {
			api.logfContext(ctx, "Migration detail mail folder report error for %s: %v", mig.ID, folderErr)
		} else {
			if folderReport == nil {
				folderReport = []db.MailFolderReport{}
			}
			payload["mail_folder_report"] = folderReport
		}
	}
	return payload
}

func (api *migrationAPI) acquireMigrationStream(w http.ResponseWriter, r *http.Request, userID string) bool {
	return acquireStreamLease(w, r, api.rateLimiter, api.clientIP(r), api.streamPool, userID, "migration-stream")
}

func (api *migrationAPI) releaseMigrationStream(userID string) {
	if api.streamPool != nil {
		api.streamPool.Release(userID)
	}
}

func isTerminalMigrationStatus(status string) bool {
	return status == "COMPLETED" || status == "COMPLETED_WITH_ERRORS" || status == "FAILED"
}

func (api *migrationAPI) handleMigrationDetailStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, ErrMigrationIdMissing)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}
	if !api.acquireMigrationStream(w, r, userID) {
		return
	}
	defer api.releaseMigrationStream(userID)

	mig, ok := api.lookupOwnedMigrationDetail(w, r, id, userID, "Error fetching migration for stream")
	if !ok {
		return
	}

	load := startingWith(mig, func(ctx context.Context) (*db.Migration, error) {
		return api.store.GetMigrationContext(ctx, id)
	})
	servePollingStream(w, r, api.logf, pollingStream{
		event:    "migration",
		interval: time.Second,
		load: func(ctx context.Context) (any, bool, error) {
			current, err := load(ctx)
			if err != nil {
				return nil, false, err
			}
			return api.migrationDetailPayload(ctx, current), isTerminalMigrationStatus(current.Status), nil
		},
	})
}
