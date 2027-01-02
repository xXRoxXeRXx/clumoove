package main

import (
	"bufio"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"backend/internal/auth"
	"backend/internal/db"
	"backend/internal/httpresp"
	"backend/internal/jobrules"
	"backend/internal/storage"
)

const (
	normalJSONBodyLimit = 1 << 20  // 1 MiB
	authJSONBodyLimit   = 64 << 10 // 64 KiB
	// Base64-encoded 2 MiB avatars need about 2.67 MiB plus JSON framing.
	avatarJSONBodyLimit = 3 << 20 // 3 MiB
)

// decodeJSONBody bounds every JSON request body and rejects trailing data.
// Reading through the end is intentional: it makes an oversized body fail even
// when its first JSON value is valid before the byte limit is reached.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if !decodeJSON(r, dst) {
		writeValidationError(w, ErrInvalidBody)
		return false
	}
	return true
}

// decodeOptionalJSONBody is decodeJSONBody for requests that may have no body.
// An absent body leaves dst unchanged.
func decodeOptionalJSONBody(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	body := bufio.NewReader(http.MaxBytesReader(w, r.Body, limit))
	if _, err := body.Peek(1); err == io.EOF {
		return true
	}
	r.Body = io.NopCloser(body)
	return decodeJSONBody(w, r, dst, limit)
}

// requireUserID turns a missing claims context into a 401. Protected handlers
// call it defensively so an accidentally unprotected route cannot be mistaken
// for an ownership failure.
func (s *APIServer) requireUserID(w http.ResponseWriter, r *http.Request) (string, bool) {
	return requireAuthenticatedUserID(w, r)
}

func requireAuthenticatedUserID(w http.ResponseWriter, r *http.Request) (string, bool) {
	userID := auth.GetUserIDFromContext(r.Context())
	if userID == "" {
		writeError(w, http.StatusUnauthorized, ErrUnauthorized)
		return "", false
	}
	return userID, true
}

// decodeJSONBodySilent applies the same bounded decoding without exposing a
// parse failure. It is used only for anti-enumeration responses. The nil
// ResponseWriter intentionally suppresses MaxBytesReader's usual 413 write.
func decodeJSONBodySilent(r *http.Request, dst any, limit int64) bool {
	r.Body = http.MaxBytesReader(nil, r.Body, limit)
	return decodeJSON(r, dst)
}

func decodeJSON(r *http.Request, dst any) bool {
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		return false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return false
	}
	return true
}

// Helpers delegate to internal/httpresp so auth middleware and API handlers
// always emit the same response envelope.
func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	httpresp.WriteJSON(w, status, data)
}

// APIErrorCode is a machine-readable error identifier sent to the client.
// The frontend localizes it via its own translation tables; the backend
// never sends localized text.
type APIErrorCode = httpresp.APIErrorCode

const (
	ErrInvalidBody                  APIErrorCode = "INVALID_BODY"
	ErrUnauthorized                              = httpresp.ErrUnauthorized
	ErrForbidden                    APIErrorCode = "FORBIDDEN"
	ErrCredentialsInvalid           APIErrorCode = "CREDENTIALS_INVALID"
	ErrRefreshTokenMissing                       = APIErrorCode(jobrules.ErrRefreshTokenMissing)
	ErrRefreshTokenInvalid          APIErrorCode = "REFRESH_TOKEN_INVALID"
	ErrSessionNotFound              APIErrorCode = "SESSION_NOT_FOUND"
	ErrRegistrationDisabled         APIErrorCode = "REGISTRATION_DISABLED"
	ErrMissingRequiredFields        APIErrorCode = "MISSING_REQUIRED_FIELDS"
	ErrEmailAlreadyExists           APIErrorCode = "EMAIL_ALREADY_EXISTS"
	ErrRateLimited                  APIErrorCode = "RATE_LIMITED"
	ErrTotpRequired                 APIErrorCode = "TOTP_REQUIRED"
	ErrTotpCodeRequired             APIErrorCode = "TOTP_CODE_REQUIRED"
	ErrTotpSessionInvalid           APIErrorCode = "TOTP_SESSION_INVALID"
	ErrTotpNotEnabled               APIErrorCode = "TOTP_NOT_ENABLED"
	ErrTotpInvalidCode              APIErrorCode = "TOTP_INVALID_CODE"
	ErrTotpSecretUnreadable         APIErrorCode = "TOTP_SECRET_UNREADABLE"
	ErrTotpAlreadyEnabled           APIErrorCode = "TOTP_ALREADY_ENABLED"
	ErrTotpNoPendingSetup           APIErrorCode = "TOTP_NO_PENDING_SETUP"
	ErrPasswordRequired             APIErrorCode = "PASSWORD_REQUIRED"
	ErrPasswordInvalid              APIErrorCode = "PASSWORD_INVALID"
	ErrMigrationIdMissing           APIErrorCode = "MIGRATION_ID_MISSING"
	ErrMigrationNotOwned            APIErrorCode = "MIGRATION_NOT_OWNED"
	ErrMigrationInvalidState        APIErrorCode = "MIGRATION_INVALID_STATE"
	ErrMigrationReindexConflict     APIErrorCode = "MIGRATION_REINDEX_CONFLICT"
	ErrTooManyActiveMigrations      APIErrorCode = "TOO_MANY_ACTIVE_MIGRATIONS"
	ErrMigrationNotFound            APIErrorCode = "MIGRATION_NOT_FOUND"
	ErrThreadsOutOfRange                         = APIErrorCode(jobrules.ErrThreadsOutOfRange)
	ErrBandwidthOutOfRange                       = APIErrorCode(jobrules.ErrBandwidthOutOfRange)
	ErrNoSourcePaths                             = APIErrorCode(jobrules.ErrNoSourcePaths)
	ErrConflictStrategyInvalid                   = APIErrorCode(jobrules.ErrConflictStrategyInvalid)
	ErrEncryptionFailed             APIErrorCode = "ENCRYPTION_FAILED"
	ErrInvalidScheduledTime                      = APIErrorCode(jobrules.ErrInvalidScheduledTime)
	ErrScheduledTimePast                         = APIErrorCode(jobrules.ErrScheduledTimePast)
	ErrSourceUrlInvalid             APIErrorCode = "SOURCE_URL_INVALID"
	ErrTargetUrlInvalid             APIErrorCode = "TARGET_URL_INVALID"
	ErrSourceConnectionFailed       APIErrorCode = "SOURCE_CONNECTION_FAILED"
	ErrTargetConnectionFailed       APIErrorCode = "TARGET_CONNECTION_FAILED"
	ErrMegaMFAUnsupported           APIErrorCode = "MEGA_MFA_UNSUPPORTED"
	ErrIMAPAuthFailed               APIErrorCode = "IMAP_AUTH_FAILED"
	ErrIMAPDisabled                 APIErrorCode = "IMAP_DISABLED"
	ErrIMAPCertificateInvalid       APIErrorCode = "IMAP_CERTIFICATE_INVALID"
	ErrIMAPServerUnreachable        APIErrorCode = "IMAP_SERVER_UNREACHABLE"
	ErrIMAPMailboxFull              APIErrorCode = "IMAP_MAILBOX_FULL"
	ErrIMAPMessageRejected          APIErrorCode = "IMAP_MESSAGE_REJECTED"
	ErrIMAPMessageTooLarge          APIErrorCode = "IMAP_MESSAGE_TOO_LARGE"
	ErrIMAPContentMismatch          APIErrorCode = "IMAP_CONTENT_MISMATCH"
	ErrIMAPRateLimited              APIErrorCode = "IMAP_RATE_LIMITED"
	ErrMailDomainInvalid            APIErrorCode = "MAIL_DOMAIN_INVALID"
	ErrListFailed                   APIErrorCode = "LIST_FAILED"
	ErrProviderUnsupported                       = APIErrorCode(jobrules.ErrProviderUnsupported)
	ErrFolderPathInvalid                         = APIErrorCode(jobrules.ErrFolderPathInvalid)
	ErrMailFolderMappingInvalid                  = APIErrorCode(jobrules.ErrMailFolderMappingInvalid)
	ErrFolderCreateFailed           APIErrorCode = "FOLDER_CREATE_FAILED"
	ErrInvalidResourceType                       = APIErrorCode(jobrules.ErrInvalidResourceType)
	ErrOauthProviderMissing         APIErrorCode = "OAUTH_PROVIDER_MISSING"
	ErrOauthOriginMissing           APIErrorCode = "OAUTH_ORIGIN_MISSING"
	ErrOauthOriginInvalid           APIErrorCode = "OAUTH_ORIGIN_INVALID"
	ErrOauthOriginUntrusted         APIErrorCode = "OAUTH_ORIGIN_UNTRUSTED"
	ErrOauthGenerationFailed        APIErrorCode = "OAUTH_GENERATION_FAILED"
	ErrOauthExchangeFailed          APIErrorCode = "OAUTH_EXCHANGE_FAILED"
	ErrOauthAccountTypeNotAllowed   APIErrorCode = "OAUTH_ACCOUNT_TYPE_NOT_ALLOWED"
	ErrOauthAdminConsentRequired    APIErrorCode = "OAUTH_ADMIN_CONSENT_REQUIRED"
	ErrSharePointSiteIDInvalid      APIErrorCode = "SHAREPOINT_SITE_ID_INVALID"
	ErrSharePointLibraryInvalid     APIErrorCode = "SHAREPOINT_LIBRARY_INVALID"
	ErrSharePointAuthRequired       APIErrorCode = "SHAREPOINT_AUTH_REQUIRED"
	ErrSharePointPermissionDenied   APIErrorCode = "SHAREPOINT_PERMISSION_DENIED"
	ErrSharePointSitesFailed        APIErrorCode = "SHAREPOINT_SITES_FAILED"
	ErrSharePointLibrariesFailed    APIErrorCode = "SHAREPOINT_LIBRARIES_FAILED"
	ErrOauthPopupBlocked            APIErrorCode = "OAUTH_POPUP_BLOCKED" // Frontend-emitted OAuth flow outcome.
	ErrOauthCancelled               APIErrorCode = "OAUTH_CANCELLED"     // Frontend-emitted OAuth flow outcome.
	ErrSyncDirectionInvalid                      = APIErrorCode(jobrules.ErrSyncDirectionInvalid)
	ErrDisplayNameRequired          APIErrorCode = "DISPLAY_NAME_REQUIRED"
	ErrPasswordMismatch             APIErrorCode = "PASSWORD_MISMATCH"
	ErrPasswordTooShort             APIErrorCode = "PASSWORD_TOO_SHORT"
	ErrPasswordTooLong              APIErrorCode = "PASSWORD_TOO_LONG"
	ErrAvatarInvalid                APIErrorCode = "AVATAR_INVALID"
	ErrAvatarTypeUnsupported        APIErrorCode = "AVATAR_TYPE_UNSUPPORTED"
	ErrAvatarTooLarge               APIErrorCode = "AVATAR_TOO_LARGE"
	ErrAdminOnly                    APIErrorCode = "ADMIN_ONLY"
	ErrSettingForbidden             APIErrorCode = "SETTING_FORBIDDEN"
	ErrSettingInvalid               APIErrorCode = "SETTING_INVALID"
	ErrScheduleIdMissing            APIErrorCode = "SCHEDULE_ID_MISSING"
	ErrScheduleNotFound             APIErrorCode = "SCHEDULE_NOT_FOUND"
	ErrSmtpConfigIncomplete         APIErrorCode = "SMTP_CONFIG_INCOMPLETE"
	ErrSmtpPortInvalid              APIErrorCode = "SMTP_PORT_INVALID"
	ErrSmtpEncryptionInvalid        APIErrorCode = "SMTP_ENCRYPTION_INVALID"
	ErrSmtpPasswordRequired         APIErrorCode = "SMTP_PASSWORD_REQUIRED"
	ErrMailNotConfigured            APIErrorCode = "MAIL_NOT_CONFIGURED"
	ErrSmtpNotConfigured            APIErrorCode = "SMTP_NOT_CONFIGURED"
	ErrSmtpDecryptFailed            APIErrorCode = "SMTP_DECRYPT_FAILED"
	ErrSmtpTestFailed               APIErrorCode = "SMTP_TEST_FAILED"
	ErrOauthProviderUnknown         APIErrorCode = "OAUTH_PROVIDER_UNKNOWN"
	ErrOauthConfigIncomplete        APIErrorCode = "OAUTH_CONFIG_INCOMPLETE"
	ErrOauthSecretRequired          APIErrorCode = "OAUTH_SECRET_REQUIRED"
	ErrNotificationChannelInvalid   APIErrorCode = "NOTIFICATION_CHANNEL_INVALID"
	ErrNotificationConfigIncomplete APIErrorCode = "NOTIFICATION_CONFIG_INCOMPLETE"
	ErrNotificationURLInvalid       APIErrorCode = "NOTIFICATION_URL_INVALID"
	ErrNotificationPriorityInvalid  APIErrorCode = "NOTIFICATION_PRIORITY_INVALID"
	ErrNotificationTestFailed       APIErrorCode = "NOTIFICATION_TEST_FAILED"
	ErrNotificationDecryptFailed    APIErrorCode = "NOTIFICATION_DECRYPT_FAILED"
	ErrNotificationURLBlocked       APIErrorCode = "NOTIFICATION_URL_BLOCKED"
	ErrResetFieldsRequired          APIErrorCode = "RESET_FIELDS_REQUIRED"
	ErrResetTokenInvalid            APIErrorCode = "RESET_TOKEN_INVALID"
	ErrEmailInvalid                 APIErrorCode = "EMAIL_INVALID"
	ErrEmailUnchanged               APIErrorCode = "EMAIL_UNCHANGED"
	ErrEmailChangeTokenInvalid      APIErrorCode = "EMAIL_CHANGE_TOKEN_INVALID"
	ErrCorsOriginUntrusted          APIErrorCode = "CORS_ORIGIN_UNTRUSTED"
	ErrSetupAlreadyCompleted        APIErrorCode = "SETUP_ALREADY_COMPLETED"
	ErrSeafileAuthFailed            APIErrorCode = "SEAFILE_AUTH_FAILED"
	ErrInternalError                APIErrorCode = "INTERNAL_ERROR"

	ErrUserDisabled           APIErrorCode = "USER_DISABLED"
	ErrUserNotFound           APIErrorCode = "USER_NOT_FOUND"
	ErrCannotModifySelf       APIErrorCode = "CANNOT_MODIFY_SELF"
	ErrLastAdmin              APIErrorCode = "LAST_ADMIN"
	ErrInvalidRole            APIErrorCode = "INVALID_ROLE"
	ErrPasswordChangeRequired APIErrorCode = "PASSWORD_CHANGE_REQUIRED"

	// Sync Engine
	ErrSyncIdMissing       APIErrorCode = "SYNC_ID_MISSING"
	ErrSyncNotFound        APIErrorCode = "SYNC_NOT_FOUND"
	ErrSyncNotOwned        APIErrorCode = "SYNC_NOT_OWNED"
	ErrSyncAlreadyRunning  APIErrorCode = "SYNC_ALREADY_RUNNING"
	ErrSyncInvalidState    APIErrorCode = "SYNC_INVALID_STATE"
	ErrSyncIntervalInvalid              = APIErrorCode(jobrules.ErrSyncIntervalInvalid)

	// Backup
	ErrBackupIDMissing           APIErrorCode = "BACKUP_ID_MISSING"
	ErrBackupNotFound            APIErrorCode = "BACKUP_NOT_FOUND"
	ErrBackupInvalidState        APIErrorCode = "BACKUP_INVALID_STATE"
	ErrBackupCronInvalid                      = APIErrorCode(jobrules.ErrBackupCronInvalid)
	ErrBackupTimezoneInvalid                  = APIErrorCode(jobrules.ErrBackupTimezoneInvalid)
	ErrBackupRetentionInvalid                 = APIErrorCode(jobrules.ErrBackupRetentionInvalid)
	ErrBackupPathsInvalid                     = APIErrorCode(jobrules.ErrBackupPathsInvalid)
	ErrBackupSourceTargetOverlap              = APIErrorCode(jobrules.ErrBackupSourceTargetOverlap)
	ErrImmichBackupUnsupported                = APIErrorCode(jobrules.ErrImmichBackupUnsupported)
	ErrBackupLockUnavailable     APIErrorCode = "BACKUP_LOCK_UNAVAILABLE"
	ErrBackupFilesUnsupported    APIErrorCode = "BACKUP_FILES_UNSUPPORTED"
	ErrBackupVerifyInvalid       APIErrorCode = "BACKUP_VERIFY_INVALID"

	// Encrypted backups
	ErrBackupPassphraseRequired  APIErrorCode = "BACKUP_PASSPHRASE_REQUIRED"
	ErrBackupPassphraseWrong     APIErrorCode = "BACKUP_PASSPHRASE_WRONG"
	ErrBackupPassphraseTooShort  APIErrorCode = "BACKUP_PASSPHRASE_TOO_SHORT"
	ErrBackupPassphraseTooSimple APIErrorCode = "BACKUP_PASSPHRASE_TOO_SIMPLE"
	ErrBackupPassphraseBusy      APIErrorCode = "BACKUP_PASSPHRASE_BUSY"
	ErrBackupPassphraseConflict  APIErrorCode = "BACKUP_PASSPHRASE_CONFLICT"
	ErrBackupNotEncrypted        APIErrorCode = "BACKUP_NOT_ENCRYPTED"
	ErrBackupKeyInvalid          APIErrorCode = "BACKUP_KEY_INVALID"

	// A new encrypted backup needs the acknowledgement that a lost passphrase
	// cannot be reset.
	ErrBackupPassphraseLossNotAcknowledged APIErrorCode = "BACKUP_PASSPHRASE_LOSS_NOT_ACKNOWLEDGED"
	// A new backup was asked to be both encrypted and unencrypted.
	ErrBackupEncryptionChoiceInvalid APIErrorCode = "BACKUP_ENCRYPTION_CHOICE_INVALID"

	// New credentials for an existing backup.
	ErrBackupAccountMismatch    APIErrorCode = "BACKUP_ACCOUNT_MISMATCH"
	ErrBackupAccountUnconfirmed APIErrorCode = "BACKUP_ACCOUNT_UNCONFIRMED"
	ErrBackupRepositoryMismatch APIErrorCode = "BACKUP_REPOSITORY_MISMATCH"
	ErrBackupCredentialsInUse   APIErrorCode = "BACKUP_CREDENTIALS_IN_USE"
	ErrBackupProfileUnreadable  APIErrorCode = "BACKUP_PROFILE_UNREADABLE"

	// Import of a backup from its target. Workers and the suspension of a user record the last three.
	ErrBackupImportNoCopy      APIErrorCode = "BACKUP_IMPORT_NO_COPY"
	ErrBackupImportExists      APIErrorCode = "BACKUP_IMPORT_EXISTS"
	ErrBackupImportReadFailed  APIErrorCode = "BACKUP_IMPORT_READ_FAILED"
	ErrBackupImportRestoreOnly APIErrorCode = "BACKUP_IMPORT_RESTORE_ONLY"
	ErrBackupImportDamaged     APIErrorCode = "BACKUP_IMPORT_DAMAGED"
	ErrBackupImportFailed      APIErrorCode = "BACKUP_IMPORT_FAILED"
	ErrBackupImportOutdated    APIErrorCode = "BACKUP_IMPORT_OUTDATED"
	ErrBackupImportTooLarge    APIErrorCode = "BACKUP_IMPORT_TOO_LARGE"
	ErrBackupImportInterrupted APIErrorCode = "BACKUP_IMPORT_INTERRUPTED"

	// Restore
	ErrRestoreNotFound            APIErrorCode = "RESTORE_NOT_FOUND"
	ErrRestorePreviewInvalidState APIErrorCode = "RESTORE_PREVIEW_INVALID_STATE"
	ErrRestoreSnapshotUnavailable APIErrorCode = "RESTORE_SNAPSHOT_UNAVAILABLE"
	ErrRestorePreviewExpired      APIErrorCode = "RESTORE_PREVIEW_EXPIRED"
	ErrRestorePreviewStale        APIErrorCode = "RESTORE_PREVIEW_STALE"
	ErrRestoreRepositoryOverlap   APIErrorCode = "RESTORE_REPOSITORY_OVERLAP"
	ErrRestoreTypeConflict        APIErrorCode = "RESTORE_TYPE_CONFLICT"
	ErrRestorePackCorrupt         APIErrorCode = "RESTORE_PACK_CORRUPT"
	ErrRestoreCredentialExpired   APIErrorCode = "RESTORE_CREDENTIAL_EXPIRED"
	ErrRestoreCancelled           APIErrorCode = "RESTORE_CANCELLED"
	ErrRestoreKeyUnavailable      APIErrorCode = "RESTORE_KEY_UNAVAILABLE"
	ErrBackupVerifyLimit          APIErrorCode = "BACKUP_VERIFY_LIMIT_INVALID"
	ErrBackupVerifyCancelled      APIErrorCode = "BACKUP_VERIFY_CANCELLED"
	ErrBackupConnectionFailed     APIErrorCode = "BACKUP_CONNECTION_FAILED"
	ErrBackupTargetNotEmpty       APIErrorCode = "BACKUP_TARGET_NOT_EMPTY"
	ErrBackupFormatInvalid        APIErrorCode = "BACKUP_REPOSITORY_FORMAT_INVALID"
	ErrBackupFormatUnsupported    APIErrorCode = "BACKUP_REPOSITORY_FORMAT_UNSUPPORTED"
	ErrBackupTransitionFailed     APIErrorCode = "BACKUP_TRANSITION_FAILED"
	ErrBackupCatalogFailed        APIErrorCode = "BACKUP_CATALOG_FAILED"
	ErrBackupScanFailed           APIErrorCode = "BACKUP_SCAN_FAILED"
	ErrBackupRunFailed            APIErrorCode = "BACKUP_RUN_FAILED"
	ErrBackupVerificationFailed   APIErrorCode = "BACKUP_VERIFICATION_FAILED"
	ErrBackupPublicationFailed    APIErrorCode = "BACKUP_PUBLICATION_FAILED"
	ErrBackupMaintenanceFailed    APIErrorCode = "BACKUP_MAINTENANCE_FAILED"

	// Connection profiles
	ErrProfileNotFound        APIErrorCode = "PROFILE_NOT_FOUND"
	ErrProfileNameExists      APIErrorCode = "PROFILE_NAME_EXISTS"
	ErrProfileInvalidProvider APIErrorCode = "PROFILE_INVALID_PROVIDER"
	ErrProfileURLRequired     APIErrorCode = "PROFILE_URL_REQUIRED"
	ErrURLContainsCredentials APIErrorCode = "URL_CONTAINS_CREDENTIALS"
	ErrImmichSyncUnsupported               = APIErrorCode(jobrules.ErrImmichSyncUnsupported)
	ErrImmichConflictStrategy              = APIErrorCode(jobrules.ErrImmichConflictStrategy)
	ErrMailConflictStrategy                = APIErrorCode(jobrules.ErrMailConflictStrategy)

	// Cloud file manager
	ErrFilesInvalidRef            APIErrorCode = "FILES_INVALID_REF"
	ErrFilesInvalidCursor         APIErrorCode = "FILES_INVALID_CURSOR"
	ErrFilesDirectoryChanged      APIErrorCode = "FILES_DIRECTORY_CHANGED"
	ErrFilesDirectoryTooLarge     APIErrorCode = "FILES_DIRECTORY_TOO_LARGE"
	ErrFilesUnsupportedOperation  APIErrorCode = "FILES_UNSUPPORTED_OPERATION"
	ErrFilesRootMutationForbidden APIErrorCode = "FILES_ROOT_MUTATION_FORBIDDEN"
	ErrFilesDirectoryNotEmpty     APIErrorCode = "FILES_DIRECTORY_NOT_EMPTY"
	ErrFilesConflict              APIErrorCode = "FILES_CONFLICT"
	ErrFilesNotFound              APIErrorCode = "FILES_NOT_FOUND"
	ErrFilesPathAmbiguous         APIErrorCode = "FILES_PATH_AMBIGUOUS"
	ErrFilesUploadLengthRequired  APIErrorCode = "FILES_UPLOAD_LENGTH_REQUIRED"
	ErrFilesUploadSizeMismatch    APIErrorCode = "FILES_UPLOAD_SIZE_MISMATCH"
	ErrFilesStreamLimitReached    APIErrorCode = "FILES_STREAM_LIMIT_REACHED"
	ErrFilesDownloadTicketInvalid APIErrorCode = "FILES_DOWNLOAD_TICKET_INVALID"
	ErrFilesProviderUnavailable   APIErrorCode = "FILES_PROVIDER_UNAVAILABLE"
	ErrFilesInvalidDestination    APIErrorCode = "FILES_INVALID_DESTINATION"
	ErrFilesNoop                  APIErrorCode = "FILES_NOOP"
	ErrFilesPartialOperation      APIErrorCode = "FILES_PARTIAL_OPERATION"
	ErrFilesArchiveLimitExceeded  APIErrorCode = "FILES_ARCHIVE_LIMIT_EXCEEDED"
)

// writeError emits a structured error response carrying only a machine-readable
// code. It deliberately omits any localized message (the frontend translates).
func writeError(w http.ResponseWriter, status int, code APIErrorCode) {
	httpresp.WriteError(w, status, code)
}

// providerURLErrorCode maps a storage.ValidateProviderURL error to its own code
// when the URL carries credentials, and to fallback otherwise.
func providerURLErrorCode(err error, fallback APIErrorCode) APIErrorCode {
	if errors.Is(err, storage.ErrURLContainsCredentials) {
		return ErrURLContainsCredentials
	}
	return fallback
}

// connectionErrorCode maps typed storage connection errors to machine-readable
// API error codes so connection tests distinguish wrong credentials, disabled
// IMAP, invalid certificates, and unreachable servers without leaking raw text.
func connectionErrorCode(err error, fallback APIErrorCode) APIErrorCode {
	switch {
	case errors.Is(err, storage.ErrMegaMFARequired):
		return ErrMegaMFAUnsupported
	case errors.Is(err, storage.ErrIMAPRateLimit):
		return ErrIMAPRateLimited
	case errors.Is(err, storage.ErrIMAPAuth):
		return ErrIMAPAuthFailed
	case errors.Is(err, storage.ErrIMAPDisabled):
		return ErrIMAPDisabled
	case errors.Is(err, storage.ErrTLSCertificate):
		return ErrIMAPCertificateInvalid
	case errors.Is(err, storage.ErrServerUnreachable):
		return ErrIMAPServerUnreachable
	default:
		return fallback
	}
}

func writeValidationError(w http.ResponseWriter, code APIErrorCode) {
	writeError(w, http.StatusBadRequest, code)
}

// writeJobRuleError reports a rule of internal/jobrules that the request violates.
func writeJobRuleError(w http.ResponseWriter, err error) {
	var ruleErr jobrules.Error
	if !errors.As(err, &ruleErr) {
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}
	writeValidationError(w, APIErrorCode(ruleErr))
}

func writeConflictError(w http.ResponseWriter, code APIErrorCode) {
	writeError(w, http.StatusConflict, code)
}

// clientIP returns a stable per-client key for rate limiting. Behind trusted
// proxies it is the X-Forwarded-For entry added by the outermost one; otherwise
// it is the connection's remote address (port stripped).
func (s *APIServer) clientIP(r *http.Request) string {
	if !s.trustedProxy {
		return clientIPFor(r, 0)
	}
	return clientIPFor(r, max(s.trustedProxyHops, 1))
}

// clientIPFor is the gateway-independent form of APIServer.clientIP.
// Each proxy appends the address it saw, so only the last trustedHops entries
// are trustworthy; anything further left was supplied by the client. A chain
// that is too short or malformed falls back to the connection's address.
func clientIPFor(r *http.Request, trustedHops int) string {
	var raw string
	if trustedHops > 0 {
		entries := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		if len(entries) >= trustedHops {
			raw = forwardedIP(entries[len(entries)-trustedHops])
		}
	}
	if raw == "" {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			raw = r.RemoteAddr
		} else {
			raw = host
		}
	}
	return sanitizeAuditToken(raw)
}

// forwardedIP parses one X-Forwarded-For entry, with or without a port. It
// returns an empty string for anything that is not an IP address.
func forwardedIP(entry string) string {
	entry = strings.TrimSpace(entry)
	if host, _, err := net.SplitHostPort(entry); err == nil {
		entry = host
	}
	if ip := net.ParseIP(strings.Trim(entry, "[]")); ip != nil {
		return ip.String()
	}
	return ""
}

// sanitizeAuditToken removes CR/LF and all control characters (C0 + DEL) from a
// value that will be persisted into structured/audit logs or used as a rate
// limiting key.
func sanitizeAuditToken(s string) string {
	const maxTokenLen = 254
	if len(s) > maxTokenLen {
		s = s[:maxTokenLen]
	}
	if !strings.ContainsAny(s, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f\x7f") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r <= 0x1f || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// isSecure reports whether the request arrived over HTTPS.
func (s *APIServer) isSecure(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return s.trustedProxy && strings.EqualFold(forwardedProto(r), "https")
}

// forwardedProto returns the scheme the browser used according to
// X-Forwarded-Proto. Chained proxies may append their own value, so only the
// first entry describes the browser's connection.
func forwardedProto(r *http.Request) string {
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return strings.TrimSpace(proto)
}

// secureCookies reports whether session cookies for this request must carry the
// Secure attribute. Only an explicit opt-in on a plain-HTTP request drops it. An
// https Origin overrides the detected scheme, so a TLS proxy that does not report
// X-Forwarded-Proto cannot downgrade the cookie.
func (s *APIServer) secureCookies(r *http.Request) bool {
	return !s.allowInsecureHTTPCookies ||
		s.requestScheme(r) != "http" ||
		strings.HasPrefix(r.Header.Get("Origin"), "https://")
}

// isTrustedOrigin reports whether a browser origin may use cookie-authenticated
// endpoints and receive OAuth results.
func (s *APIServer) isTrustedOrigin(r *http.Request, origin string) bool {
	return trustedOriginFor(r, origin, s.trustedProxy)
}

// trustedOriginFor accepts whitelisted origins and the request's own public
// origin. The latter is safe because a page on another site cannot choose the
// Host header, nor send forwarding headers without a CORS preflight.
func trustedOriginFor(r *http.Request, origin string, trustedProxy bool) bool {
	if allowedOrigins[origin] {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || origin != u.Scheme+"://"+u.Host {
		return false
	}
	scheme := requestSchemeFor(r, trustedProxy)
	return u.Scheme == scheme &&
		withoutDefaultPort(u.Host, scheme) == withoutDefaultPort(publicHostFor(r, trustedProxy), scheme)
}

// withoutDefaultPort lowercases host and drops the port implied by scheme, which
// browsers omit from Origin but proxies may keep.
func withoutDefaultPort(host, scheme string) string {
	host = strings.ToLower(host)
	if scheme == "https" {
		return strings.TrimSuffix(host, ":443")
	}
	return strings.TrimSuffix(host, ":80")
}

// writeAudit appends an audit-log entry for the current request.
func (s *APIServer) writeAudit(r *http.Request, action db.AuditAction, target string, actor string, details map[string]interface{}) {
	var uid sql.NullString
	if actor != "" {
		uid = sql.NullString{String: actor, Valid: true}
	}
	var d json.RawMessage
	if details != nil {
		if b, err := json.Marshal(details); err == nil {
			d = b
		}
	}
	store := s.audit
	if store == nil {
		store = storeFor(s.db, db.NewAuditStore)
	}
	if store == nil {
		return
	}
	store.WriteAuditLog(db.AuditEntry{
		UserID:  uid,
		Action:  action,
		Target:  target,
		IP:      s.clientIP(r),
		Details: d,
	})
}

func generateRandomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// getRedirectURI derives the OAuth callback URL from the public host. It is never
// configurable: the provider console must be registered with exactly this value.
func (s *APIServer) getRedirectURI(r *http.Request) string {
	return redirectURIFor(r, s.trustedProxy)
}

// redirectURIFor is the gateway-independent form of APIServer.getRedirectURI.
func redirectURIFor(r *http.Request, trustedProxy bool) string {
	return fmt.Sprintf("%s://%s/api/oauth/callback", requestSchemeFor(r, trustedProxy), publicHostFor(r, trustedProxy))
}

// requestScheme returns the externally visible scheme for the request. TLS
// termination at a reverse proxy is reported via X-Forwarded-Proto. When a
// trusted proxy sits in front of the API it is the TLS endpoint, so the public
// scheme is https unless X-Forwarded-Proto explicitly says otherwise. Honoring
// the header for the scheme (only) is safe because the host is resolved
// separately and gated behind TRUSTED_PROXY, so a spoofed header cannot redirect
// to an attacker-controlled host.
func (s *APIServer) requestScheme(r *http.Request) string {
	return requestSchemeFor(r, s.trustedProxy)
}

// requestSchemeFor is the gateway-independent form of APIServer.requestScheme.
func requestSchemeFor(r *http.Request, trustedProxy bool) string {
	if r.TLS != nil {
		return "https"
	}
	if trustedProxy {
		if proto := forwardedProto(r); proto != "" {
			if strings.EqualFold(proto, "http") {
				return "http"
			}
			if strings.EqualFold(proto, "https") {
				return "https"
			}
		}
		return "https"
	}
	return "http"
}

// publicHost returns the public host (including any non-default port) for the
// OAuth callback. It trusts the X-Forwarded-Host header only when a trusted
// reverse proxy sits in front of the API, and validates the candidate to
// prevent header/redirect injection. An untrusted or malformed value falls back
// to the request's Host header, which is always safe and port-preserving.
func (s *APIServer) publicHost(r *http.Request) string {
	return publicHostFor(r, s.trustedProxy)
}

// publicHostFor is the gateway-independent form of APIServer.publicHost.
func publicHostFor(r *http.Request, trustedProxy bool) string {
	if trustedProxy {
		if fwd := r.Header.Get("X-Forwarded-Host"); fwd != "" {
			// Only the first (leftmost) value is authoritative; comma-separated
			// lists may carry client-supplied copies behind a proxy.
			candidate := strings.TrimSpace(fwd)
			if idx := strings.IndexByte(candidate, ','); idx >= 0 {
				candidate = strings.TrimSpace(candidate[:idx])
			}
			if host, ok := validPublicHost(candidate); ok {
				return host
			}
		}
	}
	return r.Host
}

// validPublicHost accepts a host candidate only when it has no path, no control
// characters, and is safe to embed in a URL. It returns the trimmed host.
func validPublicHost(candidate string) (string, bool) {
	if candidate == "" {
		return "", false
	}
	if strings.ContainsAny(candidate, "\r\n\t") {
		return "", false
	}
	u, err := url.Parse("//" + candidate)
	if err != nil || u.Host != candidate || u.Path != "" {
		return "", false
	}
	return u.Host, true
}

func csvCell(s string) string {
	if s == "" {
		return ""
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	default:
		return s
	}
}

func hashToken(token string) string {
	return auth.HashToken(token)
}
