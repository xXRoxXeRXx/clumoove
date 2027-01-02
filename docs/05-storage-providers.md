# 05 – Storage Providers

Registered storage providers implement the composed `StorageProvider` interface
(`backend/internal/storage/provider.go`). Workflows use focused interfaces for the operations they need.
New providers must be registered in the catalogue (`factory.go`); only whitelisted provider strings may reach `NewProvider`.

## Cloud File Manager Capabilities

`ManagerCapabilities` in `storage/file_manager.go` is a separate optional contract from `StorageProvider`; transfer methods and `SupportsAtomicRename()` do not imply a manager operation. File deletion is exposed only through `ManagerDeleter` and sealed manager locators; a root locator is never valid for deletion. `copy` is independent of `move`: native manager copiers use provider server-side operations, while explicitly approved path-backed fallbacks (Local, SMB, SFTP, FTP, and MEGA) use exact-size streaming only after shared type, collision, root, and directory-cycle validation. Providers retain native deletion semantics, so the UI does not promise recovery. Empty and recursive directory deletion are separately advertised. Immich is flat and exposes only asset deletion through its native asset ID; it never exposes folder deletion.

---

## 1. The `StorageProvider` Interface

```go
type StorageProvider interface {
    ManagerProvider
    ProviderLifecycle
    transferCapabilities
}
```

> **Interface contract — required method.** `SupportsAtomicRename()` is a **mandatory** part of the
> interface. Every concrete provider **must** implement it, or the package will fail to compile with
> `does not implement storage.StorageProvider (missing method SupportsAtomicRename)`. There is no
> default; the compiler enforces it for values assigned to `StorageProvider`. Workflow test doubles
> need only implement the narrower interface used by that workflow. When adding a new provider, add
> this method alongside the others.
>
> - Return `true` only when the provider can atomically promote a staged `<path>.tmp` upload to `<path>`.
> - Return `false` when that promotion is not atomic (including S3, Seafile, Koofr, and Box) or unsupported (Immich).
>   The processor then uploads directly to the final path. `false` does not imply that the provider lacks
>   every rename or delete operation.

`VerificationMode()` is also mandatory. Return `cryptographic_hash` only when
`GetFileHash` provides a target hash that can be compared with a source or
streaming hash; return `size_only` when the target can only be checked for
existence and size. The verifier never calls `GetFileHash` for `size_only`
targets. In particular, Nextcloud, generic WebDAV, and MagentaCLOUD use
`size_only`: their ETags are not cryptographic integrity evidence.

`none` is reserved for targets that cannot be independently checked at all.
The verifier performs no provider calls and does not mutate the task in that
mode, so no current production provider returns it; adding one requires an
explicit job-finalization policy.

Optional capability interface:

```go
type MetadataApplier interface {
    ApplyMetadata(ctx, resourceType, filePath string, meta FileMetadata) error
}
```

When a target client implements `MetadataApplier`, the processor applies file metadata (modification
time, description, tags, etc.) after a successful upload.

### Supporting types

- `CloudResource` — `Path`, `Name`, `Size`, `IsDir`, `Hash`, `LastModified`, `Metadata`.
- `FileMetadata` — `ModifiedTime`, `Description`, `Tags`, `Starred`, `CustomProps`.
- `ErrAuth` — sentinel returned (wrapped) on HTTP 401 so the processor can detect auth failures via
  `errors.Is`.
- `ErrDuplicateUID` — SabreDAV duplicate UID (calendars); treated as `SKIP`.

---

## 2. Supported Providers

| Provider | File (`storage/*.go`) | Protocol | Auth | Resource types |
| :------- | :-------------------- | :------- | :--- | :------------- |
| `nextcloud` | `nextcloud.go` | WebDAV + OC extensions | user/pass | files, calendars (CalDAV), contacts (CardDAV) |
| `opencloud` | `opencloud.go` | WebDAV (`dav/spaces/`) + TUS 1.0.0 | user/pass or Bearer token | files only |
| `magentacloud` | `magentacloud.go` | WebDAV (fixed endpoint `https://magentacloud.de/remote.php/webdav`) | user/pass | files only |
| `koofr` | `koofr.go` | Koofr API (fixed public endpoint `https://app.koofr.net`) | email/username + application password | files only |
| `webdav` | `webdav.go` (+ `propfind.go`) | generic WebDAV | user/pass | files |
| `dropbox` | `dropbox.go` | Dropbox API v2 | OAuth2 (access token in `password` field) | files |
| `google` | `google.go` | Drive API v3 / Calendar / People | OAuth2 | files, calendars, contacts |
| `onedrive` | `onedrive.go` (+ `onedrive_calendar.go`, `onedrive_contacts.go`) | Microsoft Graph (personal OneDrive, OneDrive for Business, Outlook calendars & contacts source-only) | OAuth2 (access token in `password` field) | files; calendars & contacts (source-only, one-time migration) |
| `sharepoint` | `sharepoint.go` | Microsoft Graph (SharePoint document libraries, `/v1.0/drives/{id}`) | OAuth2 (reuses `onedrive` app credentials, `oauth://sharepoint/<library-id>` URL) | files only |
| `hidrive` | `hidrive.go` | Strato HiDrive REST API v2.1 | OAuth2 | files only |
| `s3` | `s3.go` | S3 (Wasabi, MinIO, B2, …) | access key / secret key | files |
| `smb` | `smb.go` | SMB2/SMB3 (`go-smb2`) | user/pass | files |
| `sftp` | `sftp.go` | SSH SFTP (`pkg/sftp`) | user/pass (or key), trusted SHA-256 host-key fingerprint | files |
| `ftp` | `ftp.go` | FTPS: explicit or implicit TLS | user/pass | files |
| `local` | `local.go` | Local filesystem (server-side sandbox) | none (no URL/user/pass) | files only |
| `immich` | `immich.go` | Immich stable v2 API | server URL + API key in encrypted password field | files only, one-time migrations |
| `seafile` | `seafile.go` | Seafile Web API v2.1 | server URL + user/pass (or Personal Access Token) | files only |
| `mega` | `mega.go` | MEGA Cloud Drive API over HTTPS | email/password; encrypted reusable session | files only |
| `box` | `box.go` | Box Content API v2 | OAuth2 (single-use rotating refresh tokens) | files only |
| `imap` | `imap.go` | IMAP4rev1 (implicit TLS or enforced STARTTLS) | user/pass or app password | mails only |
| `gmail` | `imap.go`, `imap_gmail.go` | IMAP4rev1 over implicit TLS (fixed host `imap.gmail.com:993`) with the Gmail extensions | OAuth2 SASL XOAUTH2 or Google app password | mails only |
| `outlook` | `imap.go` | IMAP4rev1 over implicit TLS (fixed host `outlook.office365.com:993`) | OAuth2 SASL XOAUTH2 (reuses `onedrive` app credentials, `IMAP.AccessAsUser.All`) | mails only |

SMB clients require SMB message signing, so an SMB server that cannot negotiate signing is rejected. The
current `go-smb2` API enables SMB3 encryption when the server or mounted share requires it, but does not expose
a client-side option to require encryption; use SMB only on trusted networks unless the server/share enforces
SMB3 encryption.

For Seafile username/password connections, workers share an in-memory account-token cache per server/account. A single in-flight authentication is allowed for each cache key; HTTP `429 Too Many Requests` honors the server's `Retry-After` value before another authentication is attempted. Tokens are never persisted by this cache and are removed when the server rejects them with `401` or `403`. Server-issued download/upload links use their own SSRF-validated, host-pinned client so a Seafile CDN or object-storage host can differ from the configured server; the account token is never sent to a cross-origin link. Seafile streaming uploads retain redirect rejection and have no total request deadline; connection setup remains bounded and a response must arrive within five minutes after the upload body is sent.

### Verification capabilities

| Provider | Mode | Basis |
| :------- | :--- | :---- |
| Dropbox | `cryptographic_hash` | Dropbox content hash |
| Google Drive | `cryptographic_hash` | MD5 |
| Koofr | `cryptographic_hash` | API `hash`, normalized as `MD5:<lowercase-hex>` |
| OneDrive, SharePoint | `cryptographic_hash` | QuickXor (per-file fallback to size verification when Microsoft Graph omits a hash, e.g. co-authored Office documents; logged as verified by size only). Office files on SharePoint are checked for existence and non-empty content only, because SharePoint writes library metadata into them after upload |
| HiDrive | `cryptographic_hash` | HiDrive `chash` |
| Box | `cryptographic_hash` | SHA-1 (`SHA1:<lowercase-hex>`) |
| Local | `cryptographic_hash` | SHA-1 |
| Seafile | `size_only` | Its API exposes Seafile object IDs, not a comparable SHA-1 hash of the complete file content |
| Nextcloud, OpenCloud, MagentaCLOUD, WebDAV | `size_only` | ETags are not integrity evidence (OpenCloud parses dynamic `oc:checksums` header when provided) |
| S3 | `size_only` | Multipart ETags are not comparable hashes |
| SMB, SFTP, FTPS | `size_only` | No portable target-hash API |
| Immich | `cryptographic_hash` | Asset `checksum` (Base64 SHA-1, normalized to `SHA1:<lowercase-hex>`) |
| MEGA | `size_only` | No comparable target-hash API |

Koofr uses only `https://app.koofr.net`; self-hosted, white-label, compatible-service endpoints, and mount selection are intentionally unsupported. `Connect` resolves the account's primary mount. It rejects redirects, streams multipart uploads without disk buffering, treats names case-insensitively, sanitizes slash and backslash in target names, and uploads directly to the final name for `OVERWRITE` because move is not documented as atomic.

Box (`box`) is a files-only OAuth2 provider (`account.box.com` / `api.box.com` / `upload.box.com`) using administrator-managed client credentials and single-use rotating refresh tokens serialized via compare-and-swap rotation locks. Its key behaviors are:
- **Verification & Hashing:** Exposes native file SHA-1 hashes normalized to `SHA1:<lowercase-hex>` (`cryptographic_hash`).
- **Uploads & Non-Atomic Overwrite (`SupportsAtomicRename() == false`):** Files up to `50,000,000` bytes (50 MB) use single-request multipart uploads (`attributes` before `file`, `content-md5` header carrying the 40-hex SHA-1); files larger than 50 MB use Box chunked upload sessions (`Digest: sha=<base64-sha1>`). On `OVERWRITE`, Box uploads a new version directly to the existing file ID (`POST /files/{id}/content` or `POST /files/{id}/upload_sessions`), leaving the previous version intact if the upload fails.
- **Skipped & Restricted Items:** Box Notes (`.boxnote`), Box Canvas (`.boxcanvas`), and `web_link` items are flagged with skip reasons during indexing and skipped rather than transferred. Files blocked from download by Box policy (HTTP `403`) fail permanently without retry.
- **Naming & Sanitization:** Folder listings are case-insensitive; target names sanitize `/` and `\`, trim leading/trailing spaces, prefix `.` and `..`, and enforce a 255-character limit.
- **Downloads & Thumbnails:** Download `302` redirects to `dl.boxcloud.com` are SSRF-validated and strip the `Authorization` header. The Cloud File Manager uses native folder/file IDs (root `"0"`) with marker pagination, native server-side copy, and `.png`/`.jpg` thumbnails (mapping `202 Accepted` / `Retry-After` to HTTP `429`).

Immich provider constraints: Immich is strictly a files-only, one-time migration target or source. It cannot be used as a sync source or target, nor as a backup source/target or restore destination.

OneDrive (`onedrive`) supports both personal Microsoft accounts and Microsoft 365 work/school accounts (OneDrive for Business) through the `/common` OAuth2 authority using the same administrator-managed Microsoft client ID and secret. The account type (`personal` vs `business`) is detected at runtime from Microsoft Graph (`driveType`), and existing personal connections continue to work without reconnecting. Shared-folder shortcuts are resolved to their owning remote drive, and traffic remains pinned to `login.microsoftonline.com` and `graph.microsoft.com` (sovereign clouds are unsupported). Operators must configure their Microsoft Entra app registration for multitenant + personal accounts; tenants that block user consent require administrator approval (no narrower-scope fallback). When connecting OneDrive, users may optionally opt in to read-only Outlook calendar and contact permissions (`Calendars.Read`, `Contacts.Read` — no write scopes); granted scopes are persisted per connection profile, and connections without them offer a reconnect action while file-only users never request extra permissions.

OneDrive and SharePoint enforce centralized provider-side skip rules (`graph_skip.go`) so non-transferable system content is never copied and never silently dropped (each skip is recorded in the job log with its reason, and skipped folders are not traversed):
- **Reserved `Forms` root folder (SharePoint only):** A folder named `Forms` (case-insensitive) at the library root (`/Forms`). Ordinary nested `Forms` folders (e.g. `/Docs/Forms`), files named `Forms*`, and root folders with different names (e.g. `/Forms Archive`) are not skipped.
- **Version-control folders (`_vti_*`, SharePoint only):** Folders whose names start with `_vti_` (case-insensitive, e.g. `_vti_cnf`, `_vti_pvt`, `_vti_txt`). Regular files starting with `_vti_` and folders without the `_vti_` prefix are not skipped.
- **Office lock files (`~$*`):** Temporary Microsoft Office lock files whose names start with `~$` (e.g. `~$Budget.xlsx`). Ordinary files with `~` or `$` alone, `~$` in the middle of the name, or folders are not skipped.
- **OneNote notebooks (`package.type == "oneNote"`):** Microsoft Graph `package` items of type `oneNote`. Ordinary `.one` files or `OneNote` folders without the `package` facet are not skipped.
- **SharePoint as target:** Paths that SharePoint would hide by the rules above are not written to a library. Migrations skip them with a reason, and syncs leave them out on both sides.
- **Personal Vault (`specialFolder.name == "vault"`):** Excluded from transfers, indexing, sync, backup, and the Cloud File Manager.

All OneDrive Microsoft Graph calls (listing, pagination, download, ranged download, simple and chunked upload, rename, delete, metadata updates, shared-shortcut resolution, Outlook calendar and contact listing/fetching, and File Manager operations) route through a single retrying request path (`graph_retry.go`). Throttling responses (HTTP `429 Too Many Requests` and `503 Service Unavailable`) are retried up to 5 times, honouring `Retry-After` (integer seconds or HTTP-date) or falling back to bounded exponential backoff with jitter when absent. Individual and cumulative retry waits per request are capped at 60 seconds (preventing enormous `Retry-After` headers from stalling a job), and any wait aborts immediately when the job context is cancelled. Async copy monitor polling reuses the same capped `Retry-After` handling.

### Outlook Calendar Migration (Source Only)

When a OneDrive connection has been granted the opt-in `Calendars.Read` permission, the user can migrate their **own** Outlook calendars one-time to any calendar-capable target (such as Nextcloud or Google Calendar). Shared, delegated, group, and resource/room calendars are excluded by filtering `/v1.0/me/calendars` against the signed-in user's own email/UPN from `/v1.0/me`. Outlook calendars are strictly source-only and one-time migration only (no write permissions, no sync, no backup or restore). Existing target events are always overwritten on conflict.

Microsoft Graph events are converted to standard RFC 5545 iCalendar (`.ics`) at the provider boundary (`onedrive_calendar.go`) according to the following mapping table:

| Microsoft Graph field | iCalendar (`VEVENT`) property | Mapping & notes |
| :-------------------- | :---------------------------- | :-------------- |
| `iCalUId` (fallback: `id`) | `UID` | Prefers Graph `iCalUId` for cross-system identity; falls back to Graph `id`. |
| `lastModifiedDateTime` / `createdDateTime` | `DTSTAMP`, `LAST-MODIFIED`, `CREATED` | Formatted in UTC (`YYYYMMDDTHHMMSSZ`). |
| `start`, `end`, `isAllDay` | `DTSTART`, `DTEND` | All-day events emit `VALUE=DATE:YYYYMMDD`. Single timed events emit UTC (`Z`). Timed series emit `TZID=<IANA>` with a matching `VTIMEZONE`, using `recurrenceTimeZone` or `originalStartTimeZone` translated from Windows names (e.g. `W. Europe Standard Time` → `Europe/Berlin`), so they keep their local time across daylight saving changes. A series with an unrecognized zone repeats in UTC and is logged. |
| `subject` | `SUMMARY` | RFC 5545 text-escaped. |
| `body` (`contentType`, `content`) | `DESCRIPTION` | `text` bodies map directly; `html` bodies are stripped to plain text (preserving line breaks and decoding HTML entities) and recorded in the job log (`body.html`). |
| `location` (`displayName`, `address`) | `LOCATION` | Uses `displayName` and appends non-duplicate address parts (`street`, `city`, `state`, `postalCode`, `countryOrRegion`). |
| `recurrence` (`pattern`, `range`) | `RRULE` | Maps `daily`, `weekly`, `absoluteMonthly`, `relativeMonthly`, `absoluteYearly`, `relativeYearly`, `interval`, `daysOfWeek`, `firstDayOfWeek` (`WKST`), `index` (`first`..`fourth`, `last`), and ranges `noEnd`, `numbered` (`COUNT`), `endDate` (`UNTIL`, the end of that day in the series' time zone, in UTC). Unsupported patterns/ranges are dropped and logged. |
| `cancelledOccurrences[]` | `EXDATE` | Requested per series master at download time; not part of event listings. |
| `exceptionOccurrences[]` | additional `VEVENT` with `RECURRENCE-ID` | Moved or edited occurrences, sharing the `UID` of the series. |
| `isReminderOn`, `reminderMinutesBeforeStart` | `BEGIN:VALARM` … `END:VALARM` | Emits `ACTION:DISPLAY`, `TRIGGER:-PT{N}M`, `DESCRIPTION:Reminder` when `isReminderOn` is `true`. |
| `organizer.emailAddress` | `ORGANIZER` | `ORGANIZER;CN="...":mailto:...`. |
| `attendees[]` | `ATTENDEE` | Maps `emailAddress` (`CN` + `mailto:`), `type` (`required`→`REQ-PARTICIPANT`, `optional`→`OPT-PARTICIPANT`, `resource`→`CUTYPE=RESOURCE;ROLE=NON-PARTICIPANT`), and `status.response` (`accepted`, `declined`, `tentativelyAccepted`→`TENTATIVE`, `none`/`notResponded`→`NEEDS-ACTION`). |
| `isCancelled` | `STATUS` | `CANCELLED` when `true`, otherwise `CONFIRMED`. |
| `showAs` | `TRANSP` | `free`→`TRANSPARENT`; `busy`/`tentative`→`OPAQUE`. Outlook-specific states (`oof`, `workingElsewhere`) are dropped and logged. |
| `sensitivity` | `CLASS` | `normal`→`PUBLIC`, `personal`/`private`→`PRIVATE`, `confidential`→`CONFIDENTIAL`. |
| `importance` | `PRIORITY` | `high`→`1`, `normal`→`5`, `low`→`9`. |
| `categories[]` | `CATEGORIES` | Comma-separated RFC 5545 text-escaped values. |

Google Calendar targets read `RRULE`, `EXDATE`, `RDATE`, `TZID`, attendees, reminders (up to 5 before the start), and changed occurrences (`google_ics.go`). New events are written with the Calendar `import` method and all updates use `sendUpdates=none`, so guests are not notified. The original organizer is not transferred. Invitations to single dates of a series become separate events, and changed occurrences that match no occurrence of the series are listed in the job log (`[CONVERSION_DROPPED]`).

Calendar and contact records are rendered when they are downloaded. The size recorded during indexing is an estimate and is not enforced, so records edited in between still transfer.

Properties with no standard RFC 5545 representation are never silently altered; they are dropped and recorded in the migration job log (`[CONVERSION_DROPPED]`):
- `onlineMeeting` / `onlineMeetingUrl` / `isOnlineMeeting` (Teams/Skype meeting metadata)
- `hasAttachments` (Outlook binary event attachments)
- `responseRequested=false` (Outlook "do not request responses" flag)
- `showAs` values outside RFC 5545 `TRANSP` (`oof`, `workingElsewhere`)
- `body.html` (notes that HTML formatting was stripped to plain text)
- Unrecognized Windows timezone identifiers or unsupported recurrence patterns/ranges

### Outlook Contacts Migration (Source-Only vCard Mapping)

When a OneDrive connection has the opt-in `Contacts.Read` scope, Clumoove can list the signed-in user's own Outlook contact folders (`/v1.0/me/contactFolders` plus the default Contacts folder at `/v1.0/me/contacts`) and migrate them one-time to a contact-capable target (such as Nextcloud CardDAV or Google Contacts) as RFC 2426 vCard 3.0 (`.vcf`). Shared/delegated mailboxes are never queried, `onedrive` cannot be used as a contacts target (source-only, no write permissions), contacts are not offered for sync, backup, or restore, and existing target contacts are always overwritten on conflict.

| Microsoft Graph Contact Field | vCard 3.0 Property | Notes |
| :---------------------------- | :----------------- | :---- |
| `id` | `UID` | Stable identifier for CardDAV / overwrite matching |
| `displayName` | `FN` | Falls back to `givenName` + `surname`, first email address, or `Unknown` |
| `surname`, `givenName`, `middleName`, `title`, `generation` | `N` | Structured `Family;Given;Additional;Prefixes;Suffixes` |
| `nickName` | `NICKNAME` | Escaped text value |
| `emailAddresses[].address` | `EMAIL;TYPE=INTERNET` | One line per non-empty address |
| `mobilePhone` | `TEL;TYPE=CELL` | Mobile number |
| `homePhones[]` | `TEL;TYPE=HOME,VOICE` | One line per non-empty entry |
| `businessPhones[]` | `TEL;TYPE=WORK,VOICE` | One line per non-empty entry |
| `homeAddress` (`street`, `city`, `state`, `postalCode`, `countryOrRegion`) | `ADR;TYPE=HOME` | Omitted when all components are empty |
| `businessAddress` | `ADR;TYPE=WORK` | Omitted when all components are empty |
| `otherAddress` | `ADR;TYPE=OTHER` | Omitted when all components are empty |
| `companyName`, `department` | `ORG` | `Company;Department` (or `Company` when department is empty) |
| `jobTitle` | `TITLE` | Job title |
| `birthday` | `BDAY` | Normalized to `YYYY-MM-DD` |
| `businessHomePage` | `URL` | Website URL |
| `categories[]` | `CATEGORIES` | Comma-separated escaped categories |
| `personalNotes` | `NOTE` | Newlines escaped as `\n` |
| `lastModifiedDateTime` | `REV` | UTC `YYYYMMDDTHHMMSSZ` |

Unmappable Outlook-specific properties (`imAddresses`, `manager`, `assistantName`, `spouseName`, `children`, `officeLocation`, `profession`, `yomiGivenName`, `yomiSurname`, `yomiCompanyName`, `initials`, `fileAs`) are dropped rather than silently altered and are recorded in the job log (both during indexing and on download/transfer).

---

### SFTP host identity

SFTP endpoints must include a URL-encoded `host_key` query parameter containing
the server's trusted SHA-256 SSH fingerprint, in the `SHA256:<base64>` format
emitted by `ssh-keygen`. The fingerprint must be obtained through a trusted
administrative channel; it is pinned when the provider is created, and the SSH
handshake rejects any server key that does not match. Connections without a valid
fingerprint are rejected before authentication, preventing a network attacker
from impersonating the SFTP server or receiving password authentication
credentials.

SFTP connection setup derives its 15-second maximum from the caller's context
and sets that bound as a socket deadline for both the SSH handshake and SFTP
subsystem startup; the deadline is cleared only after the session is ready.
Because `pkg/sftp` has no context-aware request API, every session operation
watches that context and closes the underlying SSH client on cancellation or a
deadline. Operations are serialized while a download stream is open, so a
cancelled stream cannot disrupt another operation; callers receive `ctx.Err()`
and the next operation establishes a fresh session.

---

## 2.1. FTPS Provider (`ftp`)

`ftp` supports files only and always uses TLS-protected FTP. It can be a source or target for migrations,
sync jobs, and connection profiles. The only accepted endpoint forms are:

- Explicit FTPS: `ftp://host:21?tls=explicit`. The server must successfully upgrade the control
  connection with `AUTH TLS`, `PBSZ 0`, and `PROT P`.
- Implicit FTPS: `ftps://host:990`. TLS starts before the FTP control handshake.

Plain FTP is not supported: `ftp://` URLs without exactly `tls=explicit` are rejected. URLs must not carry
userinfo; the username and password are persisted in the existing encrypted credential fields. URL paths
do not define an FTP root. Unknown, duplicate, or conflicting query parameters, fragments, and invalid
ports are rejected.

TLS uses the system CA trust store and validates the configured hostname through SNI. TLS 1.2 is the
minimum version. There is no certificate-validation bypass, custom CA, client certificate, active FTP, or
cleartext fallback.

The FTP control connection and every passive data connection use the DNS-rebinding-safe egress dialer.
EPSV is preferred. If the provider falls back to PASV, it uses only the port returned by the server and
always opens the data connection to the already validated control host; it ignores the PASV response's
advertised host or IP address. This prevents a malicious or misconfigured server from redirecting a data
connection to a different egress destination.

FTP does not provide portable file checksums, so the processor's integrity verification falls back to a
size comparison. FTPS supports server-side rename within the target directory and therefore supports the
temporary-upload then rename overwrite pattern.

### FTPS deployment requirements

The API and worker containers need outbound TCP access to the FTPS control port (21 for explicit FTPS or
990 for implicit FTPS) and to the passive data-port range configured on the specific FTPS server. No
inbound Docker port publication is required for FTPS. A server that requires a distinct passive data host
is intentionally unsupported because data channels are pinned to the validated control host.

### IMAP (`imap`)

`imap` connects to any standard IMAP4rev1 mail server using username and password (or app password) and
supports only the `mails` resource type.

- **Allowed URLs:** `imaps://<host>[:993]` (implicit TLS) and `imap://<host>[:143]?tls=starttls`
  (enforced STARTTLS). Plaintext `imap://` without `tls=starttls`, URL userinfo, paths, and fragments
  are rejected.
- **TLS & credential safety:** Standard CA certificate validation with SNI targeting the configured
  hostname (`TLS 1.2+`). Ignoring certificate errors is not offered. Credentials are never transmitted
  before TLS is established.
- **SSRF protection:** User-supplied hosts pass `ssrf.go` validation at construction time and are dialed
  through `egressDialer(host)` so the TCP connection goes to the validated IP.
- **Diagnostics:** Connection tests return typed error codes distinguishing wrong credentials
  (`IMAP_AUTH_FAILED`), disabled IMAP (`IMAP_DISABLED`), invalid TLS certificate or refused STARTTLS
  (`IMAP_CERTIFICATE_INVALID`), and unreachable servers (`IMAP_SERVER_UNREACHABLE`). No email addresses,
  subjects, or message contents are written to server logs.
- **Folder browsing:** Folders are listed with their nesting and Modified UTF-7 / non-ASCII names decoded
  to UTF-8. Sync and the Cloud File Manager reject `imap` with typed error codes.

### Gmail (`gmail`)

`gmail` connects to Gmail mailboxes over IMAP (`imap.gmail.com:993`, implicit TLS) using the shared IMAP
implementation and supports only the `mails` resource type. Server settings are fixed; users do not enter
a host, port, or TLS mode.

- **Two sign-in methods:**
  1. **Sign in with Google (OAuth 2.0 / SASL XOAUTH2):** Reuses the operator's existing Google OAuth
     client credentials (`instance_oauth_providers` entry for `google`). Requests the mail scope
     `https://mail.google.com/` (plus `userinfo.email` and `userinfo.profile`) **only** for `gmail`
     connections. Existing `google` (Google Drive / Calendar / Contacts) connections keep their original
     scopes and require no re-authorization.
  2. **App Password (`LOGIN` over implicit TLS):** Works without any configured Google OAuth client. The
     user enters their Gmail address and a 16-character Google App Password (requires 2-Step Verification
     on the Google account).
- **Operator notes on Google OAuth for mail:**
  - **Restricted scope & verification:** `https://mail.google.com/` is a Google **restricted scope**.
    Publishing a public OAuth app with this scope requires Google's OAuth app verification, including an
    annual CASA security assessment.
  - **7-day token expiry in Testing mode:** If the Google Cloud OAuth consent screen remains in
    **Testing** mode (up to 100 test users), Google issues refresh tokens that **expire after 7 days**,
    which interrupts multi-week migrations or recurring backups until the user re-authorizes.
  - **App password alternative:** Instances that do not verify a Google OAuth app for restricted mail
    scopes can leave Google OAuth unconfigured (or let users switch to **App password**) so Gmail users
    are never blocked.
- **Session token refresh & reconnect:** Long-lived IMAP XOAUTH2 sessions transparently refresh the
  access token and reconnect when a session ends due to token expiry without counting as a failed
  transfer. If the refresh token is revoked or expired, the connection enters the standard OAuth
  reconnect flow.

### Outlook / Microsoft 365 Mailbox (`outlook`)

`outlook` connects to the signed-in user's own Microsoft 365 or Outlook.com mailbox over IMAP
(`outlook.office365.com:993`, implicit TLS) using SASL XOAUTH2 and shares the `IMAPProvider` implementation.

- **OAuth credentials & scopes:** Reuses the operator's existing Microsoft (`onedrive`) app registration
  and respects `MICROSOFT_OAUTH_TENANT` (including `/consumers` retry on `AADSTS9002331`). Requests only
  `openid email offline_access https://outlook.office.com/IMAP.AccessAsUser.All`, keeping existing
  OneDrive and SharePoint scopes unchanged.
- **Identity without Graph:** Because Microsoft access tokens are scoped to a single resource, mail
  tokens cannot call Microsoft Graph. The mailbox address is extracted from the OIDC `id_token` returned
  by the token endpoint during sign-in; shared and delegated mailboxes cannot be selected.
- **Token refresh & long sessions:** Token refreshes preserve the IMAP scope, and long-lived IMAP
  sessions automatically refresh and reconnect on token expiry. Missing admin consent maps to
  `OAUTH_ADMIN_CONSENT_REQUIRED`, and disabled IMAP (including Exchange Online's
  `User is authenticated but not connected.`) maps to `IMAP_DISABLED`.

### Mailbox Export as `.eml` Files

Mailboxes (`imap`, `gmail`, `outlook`) can be exported to any file storage provider that supports
migration targets with folders (all 18 non-virtual file storage providers; media-only providers such
as `immich` are excluded, and file storage to mailbox is rejected):

- **File format & naming:** Each message is streamed read-only from the source mailbox and written as
  one unchanged `.eml` file named `YYYY-MM-DD_HHMM_<subject>_<short id>.eml` in the corresponding
  folder path under the chosen target directory. The 8-character short id is derived from normalized
  message identity headers so repeated runs and catch-up runs produce the same filename and create no
  duplicates. Folder and file names follow the target provider's sanitization, length, and case rules;
  messages without a subject use `no_subject`.
- **Gmail labels:** Follow the non-Gmail mailbox rules — one `.eml` file per label folder, with
  label-less messages from `[Gmail]/All Mail` exported into `/Archive`.
- **Conflict handling, verification & catch-up:** Exports always use `SKIP` and apply the target's
  standard cryptographic hash or size verification. Message state (such as read, flagged, answered,
  or keywords) is not stored in `.eml` files; users are informed before starting and directed to mail
  backups when state must be preserved. A manual catch-up run adds only newly arrived messages.

---

## 3. Range-Read & Pack Retrieval Requirements (Backup & Restore)

Storage providers serving as backup targets (where pack files `.clumoove-backup/<repo-id>/packs/*.pack` are stored) must support efficient reading of stored pack blocks. Providers that implement `storage.RangeDownloader` fetch individual 4 MiB blocks directly without downloading the entire 64 MiB pack. This also works for encrypted backups, because each block is encrypted separately. The current implementations are S3, WebDAV (including Nextcloud and OpenCloud), HiDrive, Dropbox, Google, Box, Koofr, Local, OneDrive, SharePoint, Seafile, SFTP, and SMB. Providers without `RangeDownloader` use bounded in-memory pack readers (`MAX_RESTORE_PACK_READERS`) to cache and slice blocks locally during restore runs.

---

## 4. SSRF Protection (`ssrf.go`)

`validateEgressURL` / `ValidateEgressHost` reject URLs/hosts that resolve to blocked addresses, defending
the API against Server-Side Request Forgery through the connect/browse endpoints.

- **Always blocked:** loopback (`127.0.0.0/8`, `::1`) and link-local (`169.254.0.0/16`, including the
  cloud metadata endpoint `169.254.169.254`).
- **Blocked only when `MIGRATION_BLOCK_PRIVATE=1`/`true`:** RFC1918/ULA private ranges. By default
  private ranges are **permitted** because the tool exists to migrate between self-hosted / internal
  servers.
- **DNS-rebinding (TOCTOU) defense:** validation happens both at construction time (resolve + inspect
  every IP) **and** per-connection inside `egressDialer`'s `DialContext`, which re-resolves the hostname
  and dials only a validated IP immediately before connecting. The original hostname stays in the
  request URL so TLS SNI/cert validation still targets the real name. The dialer is bound to the
  configured hostname or literal IP and rejects attempts to select a different host.
- **Redirects:** user-configured provider, S3, and notification HTTP clients do not follow redirects.
  Configure the canonical HTTPS endpoint and S3 regional endpoint directly; HTTP-to-HTTPS and S3
  regional redirect responses are returned to the caller rather than followed.
- **FTPS data channels:** `ftp` validates the configured control host for every control and passive data
  connection. EPSV is preferred; PASV never supplies a new host, only the passive data port.

### HTTPS requirement

Nextcloud, OpenCloud, generic WebDAV, Immich, Seafile, and custom S3 endpoints require HTTPS.
Plaintext HTTP endpoints and the former S3 `insecure=true` option are rejected.

---

## 5. Hash Parsing

`ParseHashString` in `backend/internal/storage/hash.go` extracts the algorithm + clean hash from provider hash strings (e.g.
`SHA1:abc123`, `MD5:…`, `SHA256:…`, `HIDRIVE:…`). The processor selects the per-provider hasher accordingly and only
computes a second (target) hasher when algorithms differ (CPU optimization).

---

## 6. Adding a New Provider

1. Create `backend/internal/storage/<name>.go` implementing `StorageProvider` (and `MetadataApplier` if
   applicable).
2. **Implement `SupportsAtomicRename() bool` and `VerificationMode() VerificationMode`.** These are required interface methods (no default). Forgetting
   it produces a compile error `does not implement storage.StorageProvider (missing method
   SupportsAtomicRename)` for each value required to implement `StorageProvider` — so add it together with the other
   methods. Return `true` when the provider supports an atomic "upload to `<path>.tmp` then rename"
   overwrite (standard file providers), or `false` when it cannot rename/delete (e.g. Immich).
   Return `cryptographic_hash` only for a comparable target hash; ETag-only and hashless targets must
   return `size_only` so verification makes only the required existence/size query.
3. Add one provider registration in `internal/storage/factory.go`, including construction,
   capabilities, validation rules and SSRF egress validation for user-supplied hosts. The
   `ValidProviders` whitelist is derived from the catalogue.
4. Add the provider to the frontend provider selector.
5. If it is an OAuth provider, wire token refresh in `internal/oauth` and the rotation daemon.
6. Update [Storage Providers](./05-storage-providers.md) and the README provider table.
