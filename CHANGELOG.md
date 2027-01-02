# Changelog

All notable changes to Clumoove will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- **Duration Estimate for Mailboxes**: Jobs under a daily provider limit, such as Gmail, now show how many days the selected mail folders take. The new endpoint `POST /api/migration/mail-folders/sizes` reports the folder sizes.
- **Mailbox Export as `.eml` Files**:
  - Mailboxes (`imap`, `gmail`, `outlook`) can now be migrated to any folder-capable file storage target (excluding virtual/media-only targets such as Immich) as readable, unchanged `.eml` files named `YYYY-MM-DD_HHMM_<subject>_<short id>.eml`.
  - Uses stable message short IDs, target provider filename/folder sanitization, `SKIP` conflict handling, target hash or size verification, Gmail label-to-folder and label-less Archive rules, and manual catch-up runs for newly arrived messages.
  - Displays a pre-start notice informing users that message state (such as read or flagged) is not exported in `.eml` files, and adds the glossary term **Export** distinguished from **Catalog Copy**.
- **Gmail Mailbox Connections (`gmail`)**:
  - Added `gmail` as the 22nd whitelisted provider (supporting the `mails` resource type), sharing the IMAP implementation with fixed host `imap.gmail.com:993` over implicit TLS.
  - Supports both **Sign in with Google** (SASL XOAUTH2 reusing the operator's configured `google` OAuth client credentials and requesting `https://mail.google.com/` exclusively for mail connections, leaving existing Google Drive/Calendar/Contacts scopes unchanged) and **Google App Password** (working without any configured Google OAuth client).
  - Transparently refreshes expired access tokens and reconnects long-lived IMAP XOAUTH2 sessions without counting as a failed transfer; revoked or expired refresh tokens route into the existing reconnect flow.
  - Documented the restricted mail scope, Google verification requirement, 7-day refresh token expiry for apps in Testing mode, and the app-password alternative in `docs/05-storage-providers.md`.
- **Outlook / Microsoft 365 Mailbox Connections (`outlook`)**:
  - Added `outlook` as the 21st whitelisted provider (supporting the `mails` resource type) sharing the `IMAPProvider` implementation over implicit TLS on the fixed host `outlook.office365.com:993` with SASL XOAUTH2 authentication.
  - Reuses the operator's existing Microsoft (`onedrive`) OAuth client credentials and `MICROSOFT_OAUTH_TENANT` setting, requesting `openid email offline_access https://outlook.office.com/IMAP.AccessAsUser.All` only for `outlook` connections while keeping OneDrive and SharePoint scopes unchanged.
  - Extracts the signed-in user's mailbox address from the OIDC `id_token` without calling Microsoft Graph, preserves the mail scope on token refresh, automatically reconnects long sessions on token expiry, and maps missing admin consent (`OAUTH_ADMIN_CONSENT_REQUIRED`) and disabled IMAP (`IMAP_DISABLED`) to typed, translated errors.
- **IMAP Mailbox Connections (`imap`)**:
  - Added `imap` as the 20th whitelisted provider (supporting the `mails` resource type) so users can connect any IMAP server with host, username, and password or app password, save it as a connection profile, test the connection, and browse nested folders including non-ASCII names.
  - Enforced implicit TLS (`imaps://`) or STARTTLS (`imap://...?tls=starttls`) with valid certificates (credentials are never sent before TLS is established) and SSRF egress validation dialing the validated address.
  - Added typed connection-test error codes (`IMAP_AUTH_FAILED`, `IMAP_DISABLED`, `IMAP_CERTIFICATE_INVALID`, `IMAP_SERVER_UNREACHABLE`) in German and English without logging email addresses, subjects, or message contents.
  - Split connection selection and the saved profile list into separate **Storage** and **Mail** blocks. Mailboxes support one-time migration, export, backup, and restore, but not sync jobs or the file manager.
- **Encrypted Backups**:
  - New backups are encrypted by default with a passphrase that only the user holds. The server can write scheduled backups with a public key but cannot read stored ones, except while a restore runs. A lost passphrase cannot be reset.
  - After every backup, Clumoove stores an encrypted recovery copy of the catalog at the target. With access to the target and the passphrase, any Clumoove instance can import the backup and restore from it. Imports never change the target. Unencrypted backups can still be restored only with their original database.
  - Added a passphrase generator, a passphrase prompt when a restore starts, and testing and changing the passphrase in the backup overview. Backup jobs are labelled "Encrypted" or "Not encrypted".
  - Existing backups stay unencrypted and keep working. They cannot be converted: create a new job with a separate, empty target folder instead.
  - **Operator upgrade note**: Upgrade the API and all workers together, and back up the database. Rolling back is not supported once an encrypted backup exists. See `docs/08-deployment.md`, section 12.
  - **Breaking API change**: `POST /api/backup` requires either `passphrase` with `passphrase_loss_acknowledged`, or `unencrypted: true`. Other requests are rejected.
- **Replacing the Credentials of a Backup Job**: A saved connection can be assigned to the source or target of an existing backup job, for example after a password change or after `ENCRYPTION_SECRET_KEY` was replaced. It must lead to the same account and, for the target, to the same repository.
- **Outlook Contacts Migration (Source-Only vCard)**:
  - Added source-only one-time migration of the signed-in user's own Outlook contact folders (`/v1.0/me/contactFolders` and default `/v1.0/me/contacts`) to contact-capable targets (Nextcloud CardDAV, Google Contacts) as RFC 2426 vCard 3.0 (`.vcf`).
  - Added directional source-vs-target resource-type capabilities in the storage provider catalogue so `onedrive` can act as a contacts source without exposing write permissions, target support, or sync/backup/restore.
  - Mapped names, emails, phones, postal addresses, organisation, job title, birthday, URL, categories, notes, and revision timestamps at the provider boundary; unmappable Outlook-specific properties are dropped and recorded in the job log, and overwrite-on-conflict applies.
- **Outlook Calendar Migration (Source Only)**:
  - Added source-only, one-time migration support for Outlook calendars on `onedrive` connections with the opt-in `Calendars.Read` permission, enabling migration to calendar-capable targets (such as Nextcloud and Google Calendar).
  - Restricted discovery to the signed-in user's own mailbox calendars (`/v1.0/me/calendars` filtered by `/v1.0/me` ownership), excluding shared, delegated, group, and resource calendars, with all Graph requests routed through the central retry path.
  - Implemented deterministic Microsoft Graph event → RFC 5545 iCalendar (`.ics`) conversion at the provider boundary covering recurrence (`RRULE`), reminders (`VALARM`), location, description, attendees/organizer, all-day events, Windows→IANA timezones, status, sensitivity, priority, and categories; unmappable properties (`onlineMeeting`, `attachments`, `responseRequested=false`, Outlook-specific `showAs`, HTML body stripping) are dropped and recorded in the job log.
  - Added directional source-vs-target resource-type capabilities (`ProviderSupportsSourceResourceType` / `ProviderSupportsTargetResourceType`) so `onedrive` is accepted only as a calendar source for one-time migrations (never as a target, sync, backup, or restore), while preserving overwrite-on-conflict semantics.
- **Microsoft SharePoint Storage Provider (`sharepoint`)**:
  - Added `sharepoint` as the 19th whitelisted storage provider across migrations, sync jobs, backup/restore, and the Cloud File Manager, targeting a chosen SharePoint document library via Microsoft Graph (`/v1.0/drives/{library-id}`).
  - Reuses the existing administrator-managed `onedrive` Microsoft Entra app registration credentials with the additional `Sites.ReadWrite.All` delegated scope, centralized Graph retry (`429`/`503`), per-file size-only verification fallback, and SharePoint/business skip rules (`/Forms`, `_vti_*`, `~$*`, OneNote packages).
  - Added authenticated Graph-based site search (`POST /api/sharepoint/sites`) and site document library listing (`POST /api/sharepoint/libraries`) endpoints using only Graph-issued identifiers (no user-typed URLs), storing the selected library in the connection URL as `oauth://sharepoint/<library-id>` with strict identifier validation and typed `SHAREPOINT_*` error codes in German and English.
- **OneDrive for Business (Work & School Accounts)**:
  - Switched Microsoft OAuth2 sign-in and token endpoints to the `/common` authority (`login.microsoftonline.com/common/oauth2/v2.0/...`) so both personal Microsoft accounts and Microsoft 365 work/school accounts connect through the existing administrator-managed `onedrive` client ID without new environment variables.
  - Added runtime account-type detection (`personal` vs `business`) from Microsoft Graph `driveType`; existing personal OneDrive connections continue working without reconnecting, while hosts remain pinned to `login.microsoftonline.com` and `graph.microsoft.com` (sovereign clouds remain unsupported).
  - Added typed machine-readable OAuth error codes (`OAUTH_ACCOUNT_TYPE_NOT_ALLOWED`, `OAUTH_ADMIN_CONSENT_REQUIRED`) with German and English translations so registration mismatches and tenant admin-consent blocks never leak raw Azure error text.
  - **Operator upgrade note**: To allow work/school accounts, update your existing Microsoft Entra app registration once to **Accounts in any organizational directory and personal Microsoft accounts** (applies to Docker Compose, Umbrel, TrueNAS, and CasaOS deployments; credentials remain managed in **Administration → System**). Tenants that restrict user consent require administrator approval for `Files.ReadWrite.All`.
- **Box Storage Provider (`box`)**:
  - Added Box as the 18th storage provider across migrations, sync jobs, backup/restore, and the Cloud File Manager using the Box Content API v2.
  - Integrated Box OAuth2 (`account.box.com` / `api.box.com`) with administrator-managed client credentials, single-use rotating refresh-token locking, and UI connection/re-authorization support.
  - Implemented SHA-1 (`SHA1:<hex>`) cryptographic integrity verification, a `50,000,000`-byte (50 MB) single-request vs. chunked upload-session switch, and non-atomic `OVERWRITE` via new-version uploads (`SupportsAtomicRename() == false`).
  - Added ranged pack downloads (`RangeDownloader`), SSRF-checked download redirects with `Authorization` header stripping, filename sanitization (case-insensitive, `/`, `\`, spaces, `.`/`..`, max 255 chars), `.boxnote`/`.boxcanvas`/`web_link` index-time skips, permanent failure on download-blocked (HTTP 403) files, native server-side copy/move/rename/delete, and thumbnail retrieval with `202 Accepted` / `Retry-After` (`429`) handling.

### Changed
- **Breaking API change**: `POST /api/sync` and `POST /api/migration/start` reject invalid settings with `400` instead of accepting or adjusting them. Omitted settings still get their defaults.
  - `threads` must be 1–16 and `bandwidth_limit_mbps` 0–1000 (`THREADS_OUT_OF_RANGE`, `BANDWIDTH_OUT_OF_RANGE`).
  - `interval_minutes` of a new sync job must be 5, 15, 30, 60, 360, or 1440 (`SYNC_INTERVAL_INVALID`). Existing sync jobs with another interval keep it and stay editable.
  - Unknown providers are rejected with `PROVIDER_UNSUPPORTED`, and provider URLs that contain a username or password with `URL_CONTAINS_CREDENTIALS`.
- **Renamed Files**: Migrations with the conflict strategy `RENAME` now name files `name (1).ext` like sync and restore, instead of `name_copy1.ext`.

### Fixed
- **Restore to WebDAV, SFTP, FTP and Local Storage**: Files and folders whose names differ only in case, such as `A.txt` and `a.txt`, now keep their names if the target keeps them apart. The preview checks this without writing to the target. If the target ignores case or the check gives no clear answer, the second one is still renamed.
- **Restore**:
  - The preview now applies the same name rules as the restore. It reports conflicts on targets that ignore case or forbid characters, and counts the contents of skipped folders.
  - Large files are uploaded in chunks, which Dropbox requires, for example.
  - A cancelled restore stops during an upload instead of after it.
  - Selecting a name that contains `_`, `%` or `\` no longer also selects other files with similar names.
  - Restores into the target directory of the backup are rejected.
- **Migration**: With `RENAME`, files that are transferred at the same time or retried can no longer choose the same target name and overwrite each other.
- **Sync**:
  - Names that the target does not allow are now changed in files and parent folders too. Such files used to fail on every run.
  - Sync jobs for the whole source root can be edited.
- **Database Outages**: Migrations and sync jobs continue after a short outage of the Clumoove database, which no longer counts as a lost connection to a provider.
- **File Manager**: If overwriting a file fails, the original is restored more reliably and temporary files are cleaned up.
- **Database Schema**: Databases that were created without `db/schema.sql` rejected long URLs and target folders and lacked several checks and `updated_at` triggers. The first start after the update corrects them.
- **Sync Edit Dialog**: The dialog now uses the same source tree and target folder picker as the file browser. The children of a selected folder appear selected, a single child can be excluded, and both trees can be used with the keyboard. A newly created target folder is selected.
- **File Browser**: Refreshing an Immich source no longer empties the tree, and deselecting a folder after a refresh also deselects its entries that are not loaded.
- **Two-Factor Authentication After Replacing `ENCRYPTION_SECRET_KEY`**: Users can sign in and disable 2FA with a backup code although their authenticator app no longer works, and are asked to set it up again. For users without backup codes, the operator can run `/app/api reset-2fa <email>` in the API container.
- **Sessions and OAuth on CasaOS, TrueNAS and Umbrel**:
  - Session refresh, logout and OAuth sign-in now accept the API's own origin without `CORS_ALLOWED_ORIGIN`. Other origins are still rejected unless configured.
  - The bundled nginx preserves the port in `Host` and the scheme reported by an upstream proxy. Derived OAuth redirect URIs can therefore change, for example by gaining a port: compare the URI under **Administration → System** with the one registered at the provider.
  - Added `ALLOW_INSECURE_HTTP_COOKIES` (off by default, enabled in the three packages) so sessions can be renewed over plain HTTP on a LAN.
- **Notifications, Verification and Database Setup**:
  - Sync job notifications are now created on installations set up from `db/schema.sql`. Until now, storing them always failed there.
  - A migration whose checksum check finds a mismatch can be verified again as soon as the file has been copied again, instead of up to two minutes later.
  - `InitDB()` now sets up a completely empty database without errors.

## [0.19.0] - 2026-09-16

### Added
- **Immich Storage Provider - Container & Album Migrations**:
  - Full support for container- and album-based Immich migrations, enabling selective transfer of specific photo albums and media containers.
  - Hierarchical album, asset, and container indexing within the migration engine and processor pipeline.
  - File browser navigation support for Immich photo albums and asset libraries.
- **Progressive Web App (PWA) Support**:
  - Added Web App Manifest (`manifest.json`), icons, and mobile web app meta tags for installable desktop and mobile usage.
- **Dashboard Navigation Redesign**:
  - Promoted dashboard navigation tabs above card headers with accompanying iconography for clearer visual hierarchy.

### Improved & Performance
- **Parallel Directory Indexing**:
  - High-concurrency worker pool for directory listings, significantly accelerating tree traversal and scan phases for large cloud directories.
- **Migration Processor & Connection Reuse**:
  - Optimized checksum verification pipeline and added tracking of already verified files to eliminate duplicate hash calculations.
  - Storage provider client caching and reuse across migration tasks, eliminating per-file connection handshake overhead.
- **Outgoing HTTP Client Standardization**:
  - Standardized `User-Agent` header (`Clumoove/<version>`) across all outbound storage provider HTTP requests.
- **File Manager & UI Enhancements**:
  - Preserved sticky toolbar top border during continuous scroll.
  - Compact responsive layout for file manager on mobile screens with icon-only upload triggers.
  - Updated folder iconography and contrast (`#71717a`).
  - Improved toggle switch alignment and deduplicated administration label.

### Security & Infrastructure
- **Non-Root Container Hardening**:
  - Hardened backend and frontend Docker containers to execute under unprivileged non-root users (`UID 10001`).
  - Configured unprivileged Nginx PID path (`/tmp/nginx.pid`) and improved runtime configuration substitutions.
  - Upgraded base images (Alpine, Go, Node) and resolved Node 20 deprecations in GitHub Actions release workflows.
  - Updated core dependencies (`grpc`, `vitest`, `@xmldom/xmldom`).

## [0.18.0] - 2026-09-09

### Added
- **Cloud File Manager - Item Mutations & Batch Operations**:
  - Direct file and directory mutations: rename, server-side move, and server-side copy for files and folders.
  - Multi-item batch operations: contextual selection toolbar enabling multi-item move, copy, download, and deletion.
  - Context menu and actions menu: right-click context menu and consolidated item dropdown for quick operations.
  - Native server-side move and copy optimizations across supported cloud providers (Google Drive, OneDrive, Dropbox, Nextcloud, Seafile, HiDrive, Immich, S3) with automatic streaming fallback for cross-profile transfers.
  - Managed directory and file deletion with optional recursive deletion for non-empty folders.
- **Cross-Profile Transfers & Transfer Center**:
  - Unified background transfer center: manage non-blocking copy and move transfers across different profiles and within the same profile.
  - Live transfer tracking: clear status indicators, progress reporting, auto-dismissing notifications, and automatic cleanup of completed transfers.
  - Increased default directory listing limit to 500 items for smoother navigation in large directories.
- **File Manager UI & Interaction Enhancements**:
  - Interactive multi-column table sorting: sort by name, size, and last modified date in ascending and descending order.
  - Selection mode ergonomics: row and grid card clicks toggle selection when items are active, preserving direct navigation when nothing is selected, with Ctrl/Cmd+click selection support.
  - Sticky header & profile sidebar: flush alignment with navigation bar (`top-16`), rounded card corners, top border preservation, and scrolling content mask.
  - Responsive & mobile layout: compact mobile list layout and responsive selection toolbar actions fitting small screens.
  - Media preview modal: widescreen aspect-ratio thumbnail previews for image and media files.
  - Visual styling: updated directory folder icon styling for improved contrast and clarity.

### Fixed
- **HiDrive Storage Provider**:
  - Resolved directory rename path resolution and omitted invalid `on_exist` parameter on directory rename requests.
- **File Operations**:
  - Prevented invalid destination error on rename by isolating destination parent path derivation and routing requests through dedicated provider endpoints.
- **Transfer Center & Banners**:
  - Corrected state handling to hide completed background transfers and automatically dismiss finished batch mutation banners.

## [0.17.0] - 2026-09-03

### Added
- **TrueNAS SCALE Deployment & Community App Packaging**:
  - Official TrueNAS SCALE 24.10+ (Electric Eel) catalog manifests (`app.yaml`, `ix_values.yaml`, templates) and docker-compose deployment assets.
  - Dedicated container permissions init and isolated database/queue networking.
- **CasaOS & ZimaOS App Store Manifests**:
  - CasaOS/ZimaOS packaging manifests with custom branding assets, port mappings, and bind-mount configurations.

### Fixed
- **S3 Storage Provider**:
  - Fixed multipart uploads failing with HTTP 500 `InternalError` during `UploadPart` on Railway Storage Buckets (Tigris), MinIO, and other S3-compatible providers by configuring `RequestChecksumCalculationWhenRequired` and removing chunked trailer checksums (`aws-chunked`) from multipart uploads.

## [0.16.0] - 2026-08-26

### Added
- **Snapshot Backup & Restore Engine**:
  - Incremental block-level deduplication: files are sliced into 4-MiB SHA-256 blocks, deduplicated against `backup_blocks`, and packed into immutable 64-MiB packs under `.clumoove-backup/<repository-id>/packs/`.
  - Two-phase restore pipeline: Phase 1 computes mandatory read-only conflict previews (`POST /api/backup/{id}/snapshots/{snapshotID}/restore/previews`) with fingerprinting; Phase 2 executes the preview streaming blocks via Range reads or bounded buffers.
  - Retention policies & lifecycle maintenance: automated snapshot pruning (1–365 retention count) and repository integrity checks (`METADATA`, `BUDGETED`, `FULL`) with live SSE progress.
  - Visual cron schedule builder: interactive visual recurrence builder and human-readable cron summaries in the frontend.
  - Dedicated backup dashboards: visual snapshot browser, item catalog search, run histories, and live maintenance diagnostics.
  - Multi-channel completion notifications: full delivery support for Email, Telegram, Discord, Gotify, and ntfy on completed/failed backup runs.
- **Umbrel App Store Packaging**:
  - Official Umbrel App Store package manifests (`umbrel-app.yml`, `docker-compose.yml`) supporting umbrelOS.
  - 1-Click web onboarding via `app_proxy` with dynamic key segregation derived from `APP_PASSWORD`.
  - Configured `backupIgnore` rules for ephemeral Redis queue data.

### Improved & Fixed
- **Database Migrations & Reliability**:
  - Added automatic creation of PostgreSQL trigger function `update_updated_at_column()` in `InitDB()` to guarantee smooth cold-start migrations on fresh databases.
  - Added `backup` and `restore` event kinds to notification check constraints.
  - Handled WebDAV directory self-references and improved stalled backup run recovery.
- **Frontend & UX**:
  - Optimized mobile navigation tab layout and hid native scrollbars on the dashboard.
  - Unified action buttons across migration, sync, and backup dashboards.

## [0.15.0] - 2026-08-19

### Added
- **Cloud File Manager**:
  - Direct cloud browsing, folder creation, and file management across supported providers (Google Drive, OneDrive, Dropbox, Nextcloud, OpenCloud, HiDrive, Seafile, Koofr, MagentaCLOUD, Immich, Local).
  - Dual layout support: switch between a detailed List View and a rich Grid View with responsive cards and persisted view mode preference.
  - In-browser file preview modal supporting Images, PDFs (with bundled worker), Office documents (.docx, .xlsx, legacy .xls via SheetJS), Audio and Video (with autoplay), Plaintext, and file metadata.
  - Fast thumbnail generation and display with rate-limiting backoff/retry and smooth fade-in animations across Google Drive, OneDrive, HiDrive, Seafile, Koofr, and MagentaCLOUD.
  - Multi-file uploads with a floating bottom-center queue overlay, 4 concurrent upload worker slots, and configurable conflict resolution strategies (Overwrite, Rename, Skip).
  - Secure preview and download mechanics via AES-GCM encrypted profile references and single-use Redis tickets without exposing tokens or filesystem paths in URLs.
- **Koofr Cloud Storage Provider**:
  - Native integration for Koofr (`koofr`) cloud storage for migrations, sync passes, and file management using fixed endpoint `app.koofr.net`, application password authentication, and cryptographic MD5 integrity verification.
- **Centralized Iconography & File Icons**:
  - Unified icon hub (`icons.ts`) and MIME-type aware file icons (`FileIcon`) with tailored SVG artwork for all cloud providers (Koofr, MEGA, OneDrive, S3, OpenCloud, Local).

### Improved & Security Hardened
- **Storage & Security Protections**:
  - Google Drive Thumbnail SSRF Hardening: Enforced domain allowlist verification for external Google thumbnail image requests.
  - Local Storage Hardening: Used static descriptor references for descriptor wrapping in Unix-anchored sandbox operations.
  - Decrypted Credential Lifecycle: Enforced idempotent memory zeroing for decrypted passwords and OAuth refresh tokens during profile resolution.
  - Seafile & MagentaCLOUD File Management: Fixed thumbnail API endpoints and mapped root library creation to unsupported operation status.
  - Directory Size Bounds: Capped directory listings in file manager to prevent excessive memory usage.
- **Frontend Architecture & UX**:
  - Lazy-loaded preview worker chunks for Excel and Word documents to optimize bundle size and startup speed.
  - Added race-condition mitigations and navigation guards for rapid directory switching in the file browser.
  - Full English and German internationalization (i18n) for all file manager, preview, and upload dialog features.

### Fixed
- **Navigation & Preview Stability**: Resolved PDF preview worker re-renders, fixed connection settings navigation stability, and resolved download ticket type narrowing in preview dialogs.

## [0.14.0] - 2026-08-12

### Added
- **Umbrel One-Click App Deployment**: Added official Umbrel deployment manifest (`deploy/umbrel/umbrel-app.yml` & `docker-compose.yml`) for seamless 1-click self-hosted installation.
- **Worker Forced Shutdown Support**: Implemented SIGTERM/SIGINT forced shutdown handling for background worker tasks to drain transfers cleanly.

### Improved & Security Hardened
- **Multi-Provider Reliability & Security**:
  - WebDAV / Storage: Hardened WebDAV provider operations and path resolution.
  - Special Providers (Local, HiDrive, Immich, Seafile, MEGA): Resolved TOCTOU symlink risks in Local provider, fixed Immich goroutine leaks on context cancellation, resolved HiDrive partial upload idempotency failures, and corrected MEGA non-atomic rename paths and session decoding.
  - OAuth Providers (Dropbox, Google Drive, OneDrive): Hardened Dropbox emoji-path encoding and credential retention, fixed Google Drive path panic triggers and pagination bugs.
  - Hashing & Verification: Corrected QuickXor hash computation and Dropbox hash classification; improved PROPFIND retry logic.
  - File Protocol Providers (FTP, SFTP, SMB, S3): Hardened authentication error handling for S3/SMB, enforced context deadlines for connection setup, and corrected SFTP hash handling.
  - Security & Egress Validation: Bounded egress IP validation and mitigations for DNS rebinding.
- **Backend Core, Queue & Rate Limiting**:
  - Bandwidth Rate Limiting: Isolated download and upload direction token buckets to eliminate bandwidth cross-throttling.
  - Queue & Sync State Engine: Hardened continuous sync pass state transitions, worker pass generation fencing, and added recovery daemon for stale migration indexing tasks.
  - Security & Auth Hardening: Enforced CSRF origin check on refresh cookie endpoints, pinned TOTP settings and atomic single-use recovery code consumption, hardened credential encryption envelope (`v1:` format), and tightened authentication flows.
  - Observability & Log Redaction: Enhanced JSON `slog` log redaction for sensitive credentials across API and worker processes.
- **Frontend UI & Accessibility**:
  - Modern Technical Typography: Adopted Open Sans font for clean technical text rendering across dashboard views.
  - Accessible UI Primitives: Upgraded `Button`, `ConfirmationDialog`, `Tabs`, `StatusBadge`, and `TransferCard` components with `forwardRef` support, explicit ARIA labels for icon-only buttons, dynamic type assertions, and robust focus management.
  - Form Resilience & State Management: Fixed auth/sync forms, enhanced OAuth re-auth guards, and eliminated re-render loops in file tree modals.
  - Internationalization (i18n): Updated German and English locale catalogs to achieve full UI string parity.

### Fixed
- **Transfer & Sync Stability**: Resolved edge-case file stream cancellations, directory creation race conditions, and lingering worker process locks.
- **UI Error Boundaries**: Prevented UI crashes on disconnected SSE streams and surfaced connection errors directly within the file browser.

## [0.13.0] - 2026-08-09

### Added
- **Mega Storage Provider**: Integrated personal Cloud Drive support (`mega`) for zero-disk streaming file migrations, including root directory uploads, parent path creation, and serialized target operations.
- **Seafile Storage Provider**: Added Seafile provider (`seafile`) supporting personal and library file transfers, shared authentication token caching across tasks, nested directory creation, resumable streaming uploads, and unicode symbol sanitization.
- **OpenCloud Storage Provider**: Added OpenCloud storage provider support (`opencloud`) with seamless WebUI connection form integration.
- **Renewable Session Management**: Implemented renewable login sessions (`/auth/sessions`) with atomic single-transaction token refresh, active session listing, and granular session revocation.
- **Unified Structured `slog` Logging**: Introduced centralized JSON `slog` logging package (`backend/internal/observability`) with request correlation (`X-Request-ID`), level-aware redaction for sensitive fields/URLs, expanded error classification, and frontend dev logger with error boundaries.

### Improved & Security Hardened
- **Redesigned Provider Selection UI**: Upgraded provider selector to a responsive 2-column layout with authentic brand and protocol icons (`react-icons`), 50/50 split width, clean host cards, and refined button actions.
- **Enforced Secure Provider Endpoints**: Required HTTPS for user-configured storage providers (`nextcloud`, `opencloud`, `webdav`, `immich`, `seafile`, custom `s3`) and blocked plaintext HTTP endpoints.
- **SMB Connection Hardening**: Enforced SMB message signing across SMB connections to protect data in transit.
- **Account Enumeration Protection**: Masked login lockout responses with generic authentication failure codes to prevent user enumeration.
- **TOTP Recovery Hardening**: Enforced single-use atomic consumption of TOTP recovery codes before session authorization proceeds.
- **Notification Secret Protection**: Zeroed decrypted notification credentials immediately after delivery attempts.
- **Generation-Fenced Sync Verification**: Implemented database generation fencing for continuous sync checksum passes to enforce single-writer guarantees across worker processes.

### Fixed
- **Seafile & Mega Transfer Reliability**: Fixed root library uploads, parent folder creation race conditions, and long-running streaming upload timeouts for Seafile and Mega providers.
- **Worker & Storage Resilience**: Resolved S3 idle connection leaks, bounded SFTP session setup and operation cancellation, and ensured task-scoped provider connections in worker routines.
- **Atomic Outbox Notifications**: Hardened notification outbox state transitions to ensure atomic completion and delivery reporting.

## [0.12.0] - 2026-08-07

### Added
- **Editable Sync Jobs**: Added support for editing schedule, selected paths, and target configurations for existing continuous synchronization jobs.
- **Bulk Delete for Transfers & Sync Jobs**: Added multi-select bulk deletion capability for migrations and continuous sync jobs in the Web UI.
- **Missing Path Resilience for Sync Jobs**: Optimized continuous sync root path selection and added graceful handling for missing source paths across storage providers.

### Improved & Security Hardened
- **Admin-Managed OAuth Credentials**: Replaced static environment variable OAuth credentials (`*_CLIENT_ID` / `*_CLIENT_SECRET`) with AES-256-GCM encrypted database storage in `instance_oauth_providers`, configurable via the Admin UI.
- **Dynamic & Secure OAuth Redirect URIs**: OAuth redirect URIs are derived dynamically from request context and `X-Forwarded-Proto`, defaulting securely to HTTPS behind trusted proxies.
- **File Timestamp Preservation**: Preserved source file modification timestamps (`mtime`) across supporting target storage providers.
- **Bounded Worker Lock Memory**: Replaced unbounded map growth in processor locks with reference-counted keyed mutexes to reduce worker memory overhead.

### Fixed
- **WebDAV System Conflicts**: Improved WebDAV status 400 handling and conflict resolution during streaming file transfers.
- **Immich Integration**: Streamlined Immich targets to library-only mode and silently skipped non-media files during migration indexing.
- **Sync Browse Credentials**: Fixed deferred password zeroing in `handleBrowseSyncJob` to prevent authorization errors during sync target browsing.
- **UI & Modal Stabilization**: Fixed infinite re-render loops in sync edit mode, restored file tree modal UI parity, and surfaced connection/browse error messages in `FileBrowser`.
- **Linux Build Compatibility**: Replaced platform-specific syscalls with `UtimesNanoAt` for clean Linux cross-compilation.

## [0.11.0] - 2026-08-05

### Added
- **Automatic Failed Task Retries**: Added background task retry engine (`FAILED_RETRYING` task status) that automatically re-executes transient failed migration tasks prior to entering final integrity verification.
- **Immich Target Asset ID & SHA-1 Verification**: Implemented target asset ID tracking and Base64 SHA-1 verification for Immich storage targets.
- **User Last Login Tracking**: Added `last_login_at` timestamp tracking to user authentication flows, admin API endpoints, and Admin UI user tables.

### Improved & Security Hardened
- **Verification Engine Optimization**: Optimized post-migration verification by skipping redundant remote target hash queries for `size_only` target providers (WebDAV, Nextcloud, MagentaCLOUD, FTPS).
- **Single-Writer Verifier Fencing**: Implemented PostgreSQL database leases and generation fencing for migration verification passes to enforce single-writer guarantees across multi-instance worker processes.
- **Cancellation Task Fencing**: Enhanced indexer and task management to prevent new task creation while migration cancellation is actively in progress.

### Fixed
- **Notification Deliveries Parameter Casting**: Fixed PostgreSQL type errors in notification delivery queries by explicitly casting `event_id` and `user_id` parameters to `UUID`.
- **Bulk Task Insert Type Safety**: Fixed parameter type casting for `file_size` and task metadata in bulk task insertion queries.
- **Completion Email Default**: Enabled completion email notifications by default when an instance SMTP server is configured.

## [0.10.0] - 2026-08-03

### Added
- **Centralized Instance SMTP Configuration**: Replaced environment variable SMTP configuration with encrypted database-backed instance SMTP settings, manageable via the Admin UI with test mail delivery functionality and per-user email notification preferences.
- **OneDrive QuickXor Hash Verification**: Implemented non-cryptographic QuickXor checksum computation and streaming verification for Microsoft OneDrive file transfers.

### Improved & Security Hardened
- **Multi-Provider Data Integrity Engine**: Retains target native streaming hashes (including HiDrive `chash` and OneDrive `QuickXor`) when source and target providers use different hash algorithms, enabling precise post-transfer checksum verification.
- **HiDrive Integration**: Enhanced HiDrive provider with native target `chash` validation and automatic URL-decoding of directory listing paths to prevent path mismatch 404 errors.

### Fixed
- **Google Drive Uploads**: Ensured target directory hierarchy is created prior to file streaming to prevent missing parent folder errors.
- **HiDrive Concurrent Upload Directory Race**: Fixed race condition handling when creating parent directories during concurrent file uploads on HiDrive.

### Documentation
- Updated `README.md` and provider documentation for Microsoft OneDrive and HiDrive native content hashing.

## [0.9.0] - 2026-08-02

### Added
- **OneDrive Personal Provider**: Added full support for Microsoft OneDrive Personal accounts (Graph API), including handling of shared folder shortcuts and remote drive resolution.
- **FTPS Storage Provider**: Added secure FTPS provider supporting explicit (`ftp://host:21?tls=explicit`) and implicit (`ftps://host:990`) TLS with DNS-rebinding-safe passive data connections.
- **Branded Responsive Email Templates**: Introduced responsive, beautifully styled HTML email notification templates for migration completions and alerts.
- **Docker & CI/CD Release Pipeline**: Added automated multi-arch Docker release workflows, buildhost optimizations, Node 24 support, and native Go cross-compilation in Dockerfiles.

### Improved & Security Hardened
- **SMTP & Notification Security**: Comprehensive hardening of SMTP delivery including header sanitization, control character stripping, mailbox normalization, and content injection protection.
- **OAuth Callback Security**: Isolated OAuth callback script parameters, target origin validation, untrusted origin reflection prevention, and automatic re-authentication for failed transfers.
- **Queue & Sync Reliability**: Generation fencing for continuous sync passes, staged overwrite upload cleanup, and task claim fencing to prevent job starvation under heavy load.
- **Local Storage Provider**: Improved local directory listing offsets, cursor isolation, and handle-relative operation safety.

### Fixed
- Fixed MagentaCLOUD WebDAV uploads path resolution.
- Fixed translation string replacement sanitization in i18n utility.
- Fixed single-use administrative setup concurrency race.
- Fixed OneDrive shortcut resolution sharing across parallel file transfers.
- Fixed false positive key-derivation security warnings in crypto package.

### Dependencies
- Updated frontend & backend dependencies (Node 24, Vite 6, Vitest 4, heroicons, i18next).

## [0.8.0] - 2026-07-20

### Added
- Initial release of Clumoove multi-cloud migration platform.
