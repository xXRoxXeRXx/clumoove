# Storage Providers

## Core Interface Requirements
All storage sources and targets must implement `StorageProvider` in `backend/internal/storage/provider.go` and be registered in `factory.go`. The interface requires:

- `SupportsAtomicRename() bool`: Return `true` only if the target supports atomic promotion from `<path>.tmp` to `<path>`. Return `false` for non-atomic targets (e.g. S3, Seafile, Koofr, Immich, Box), which stream directly to the final path.
- `VerificationMode() VerificationMode`:
  - `cryptographic_hash`: Use only when comparable cryptographic hashes are available (e.g., SHA-1, MD5, SHA-256, QuickXor, HiDrive chash).
  - `size_only`: Mandatory for ETag-only, hashless, or non-comparable providers (Nextcloud, WebDAV, MagentaCLOUD, Seafile, FTP, MEGA). Skips `GetFileHash` and verifies existence and size.
  - Immich uses target asset ID + Base64 SHA-1 (`SHA1:<hex>`) with asset-ID size fallback.

## Provider Whitelist
Only accept these 22 explicitly whitelisted providers:
`nextcloud`, `opencloud`, `webdav`, `dropbox`, `google`, `onedrive`, `sharepoint`, `hidrive`, `smb`, `s3`, `sftp`, `ftp`, `magentacloud`, `koofr`, `local`, `immich`, `seafile`, `mega`, `box`, `imap`, `gmail`, `outlook`.

Never pass unvalidated provider strings to `storage.NewProvider`.

## Provider-Specific Rules

| Provider | Constraints & Implementation Nuances |
|----------|---------------------------------------|
| **Nextcloud / OpenCloud / WebDAV** | HTTPS required. Egress SSRF validated. Uses `size_only` verification (ETags are not cryptographic integrity evidence). |
| **Seafile** | In-memory token cache per server/account (1 in-flight auth per key, respects HTTP 429 `Retry-After`, cleared on 401/403). Download/upload URLs use SSRF-validated, host-pinned client; never leak account token cross-origin. No total request deadline on streaming upload, bounded setup, 5-min post-body timeout. `size_only` verification. |
| **MEGA** | Files-only Cloud Drive. Email/password with forced HTTPS. Stores session ID and master-key material encrypted. Excludes MFA accounts. Rejects ambiguous same-name siblings. `size_only` verification. |
| **Koofr** | Files-only fixed public endpoint (`https://app.koofr.net`). App password with email/username. Primary mount only (no custom endpoints). Normalized MD5 hashes (`cryptographic_hash`). Case-insensitive; sanitizes slash/backslash. `SupportsAtomicRename() == false`. |
| **FTP / FTPS** | Files-only FTPS (`ftp://host:21?tls=explicit` or `ftps://host:990`). Rejects plain unencrypted FTP and URL userinfo. Standard CA verification with SNI. Egress-dialed control/data connections; EPSV preferred, PASV uses control host IP with announced port. `size_only` verification. |
| **SMB** | Requires message signing. Uses SMB3 encryption if server requires it. Recommended only on trusted networks unless encryption is enforced. |
| **OneDrive** | Microsoft Graph personal & work/school (OneDrive for Business) accounts via `/common` authority (API sign-in configurable to `consumers` with `MICROSOFT_OAUTH_TENANT`; token requests retry `/consumers` on AADSTS9002331, which must never be classified as a revoked token); account type (`personal`/`business`) detected at runtime from Graph `driveType`. Hosts pinned to `login.microsoftonline.com` and `graph.microsoft.com` (sovereign clouds unsupported). All Graph calls route through one centralized retry path (`graph_retry.go`): retries HTTP `429`/`503` up to 5 times, honours `Retry-After` (or bounded exponential backoff with jitter), caps total wait at 60 s even on enormous `Retry-After` values, and aborts waits immediately on context cancellation. Supports files and shared-folder shortcuts via remote drive/item resolution. Centralized skip rules (`graph_skip.go`, shared with SharePoint) skip and log `~$*` Office lock files, OneNote packages (`package.type == "oneNote"`), and Personal Vault (`specialFolder.name == "vault"`); the reserved `/Forms` root folder and `_vti_*` folders are skipped only in SharePoint libraries. Supports Outlook **calendars** (`onedrive_calendar.go`, opt-in `Calendars.Read`) and **contacts** (`onedrive_contacts.go`, opt-in `Contacts.Read`) as **source-only**, one-time migration resource types (no write scopes, no target support, no sync/backup/restore): lists only the signed-in user's own calendars/contact folders (excludes shared/delegated/group/resource mailboxes), converts Graph events to RFC 5545 `.ics` and contacts to RFC 2426 vCard 3.0 `.vcf` at the provider boundary, records dropped unmappable properties in the job log, and overwrites on conflict. Verification: Graph `QuickXor` hash when present; when Graph returns no hash for a file (e.g. co-authored Office documents), verification falls back per-file to size comparison (size mismatches still fail) and the job log records a `verified by size only` entry while hashed files retain full cryptographic verification. |
| **SharePoint** | Microsoft Graph document library provider (`sharepoint.go`, `/v1.0/drives/{library-id}`) reusing OneDrive's OAuth client credentials (plus `Sites.ReadWrite.All` delegated scope), centralized retry (`graph_retry.go`), per-file size-only hash fallback, no size/hash comparison for Office files (SharePoint rewrites them after upload; `RewritesContent` in the catalogue, `content_rewrite.go`), skip rules (`graph_skip.go`), filename/400-rune path rules, and full file-manager capabilities. Site search (`POST /api/sharepoint/sites`) and site library listing (`POST /api/sharepoint/libraries`) use only Graph-issued identifiers; no user-typed URL ever reaches the network (zero new SSRF surface). Connection URL stores `oauth://sharepoint/<library-id>` with strict validation (no slashes, no host, max 256 chars). Files only; hosts pinned to `login.microsoftonline.com` and `graph.microsoft.com`. |
| **Box** | Files-only Box Content API v2 over OAuth2 (single-use rotating refresh tokens; admin-managed client credentials). `SupportsAtomicRename() == false`: `OVERWRITE` uploads a new version directly to the existing file ID. `cryptographic_hash` verification (`SHA1:<hex>`). Direct upload up to 50,000,000 bytes (50 MB); chunked upload sessions above 50 MB. Skips `.boxnote`, `.boxcanvas`, and `web_link` items; download-restricted files (HTTP 403) fail permanently. Case-insensitive; sanitizes `/` and `\`, trims spaces, prefixes `.`/`..`. Implements `RangeDownloader` and strips `Authorization` on SSRF-validated download redirects. |
| **SFTP** | URL must include trusted `host_key` SHA-256 fingerprint; SSH handshake rejects all others. 15 s socket timeout; cancellation terminates SSH client. |
| **Local** | Zero credentials. Unix only: sandboxed within `LOCAL_STORAGE_ROOT/users/<user-id>` using root-anchored `openat`/`O_NOFOLLOW` traversal to prevent symlink races. Windows mutations unavailable. Files only; requires validated user ID. Only visible in UI if `LOCAL_STORAGE_ROOT` is configured. |
| **Immich** | URL + API key in encrypted password field. Files-only one-time migrations (no sync, backup, or restore). Virtual `/Timeline` and `/Albums` browsing. Native duplicate `SKIP`. Target directory maps to a single album (no nested folders). No atomic rename (`false`). |
| **S3** | HTTPS only (plain HTTP and `insecure=true` are unsupported). Custom endpoints validated for SSRF. `SupportsAtomicRename() == false`. |
| **IMAP** | Mails-only (`mails` resource type). Implicit TLS (`imaps://host:993`) or enforced STARTTLS (`imap://host:143?tls=starttls`) with valid TLS certificates; plaintext and URL userinfo are rejected, and credentials are never sent before TLS is established. User-supplied hosts pass SSRF validation and dial the validated IP with SNI set to the configured hostname. Sync and the file manager reject `imap` with typed error codes. |
| **Outlook (`outlook`)** | Mails-only (`mails` resource type) sharing `IMAPProvider` on fixed host `outlook.office365.com:993` (implicit TLS, SASL XOAUTH2). OAuth-only, reusing `onedrive` Microsoft app credentials and `MICROSOFT_OAUTH_TENANT` with `openid email offline_access https://outlook.office.com/IMAP.AccessAsUser.All` (never added to OneDrive/SharePoint). Mailbox address comes from OIDC `id_token` (no Graph call); shared/delegated mailboxes cannot be selected. Token refresh keeps the IMAP scope and long sessions reconnect with a refreshed token on expiry. |

## Resource Types & Conflict Resolution
- **Resource Types**: `files`, `calendars`, `contacts`, `mails`.
  - **Calendars & Contacts**: Always **overwritten** on conflict (dynamic data — `SKIP` would leave stale records).
- **File Conflict Modes**:
  - `SKIP`: Skips transfer (with size-match short-circuit).
  - `OVERWRITE`: Staged to `<file>.tmp` and promoted atomically if `SupportsAtomicRename() == true`; uploaded directly to final path if `false`.
  - `RENAME`: Appends incremental suffix (up to 100 attempts). Migration tasks reserve their path in `migration_path_reservations`, across workers and until the task is deleted, so a retry keeps it. `SKIP` and `OVERWRITE` do not reserve the planned path, only a name chosen after a case collision.
- **File Manager Uploads**: Path-based providers use the shared flow in `manager_adapter.go`; do not copy its conflict handling into a provider `UploadManager`. Set `ManagerReplacesInOneStep` in the catalogue only if `RenameFile` replaces an existing file (otherwise the original is moved to `.bak` and restored on failure), and `ManagerUploadInspectsTarget` to look up the target path instead of listing its directory. After a failed one-step replace, the staged `.tmp` is kept on purpose if the server may still be working or the original is not confirmed in place, because it may be the only copy.
- **Sanitization & Collisions**: Filename sanitization (`internal/sanitize`) and case-collision resolution run first for case-insensitive targets.

## Streaming Transfers & Integrity (3-Way Hash Check)
- **Zero Disk Retention**: Streams transfers via RAM buffers; files > 50 MB use chunked upload.
- **Integrity Verification**:
  - `io.TeeReader` computes streaming hash (`SHA1` default; `MD5`, `SHA256`, `DROPBOX`, `QUICKXOR`, or HiDrive `chash`). Each provider declares its algorithm via `NativeHash` (and `IgnoresListedSourceHash` for WebDAV) on its `providerCatalogueEntries` entry; `processor` never switches on provider names.
  - Target server hash is compared with computed streaming hash. HiDrive source-to-target compares native hashes directly.
  - Decodes URL-escaped API paths before indexing to avoid double-escaped 404s.
  - If target hashes cannot be compared, falls back to size comparison to prevent false corruption errors.
