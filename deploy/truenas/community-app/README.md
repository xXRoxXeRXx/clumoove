# Clumoove

Clumoove is a self-hosted cloud data migration and synchronization platform for files, calendars, and contacts.

## Features

- Transfer and synchronize data between providers (Nextcloud, OpenCloud, MagentaCLOUD, Google Drive, Dropbox, OneDrive, SharePoint, HiDrive, Box, S3, WebDAV, SMB, SFTP, FTPS, Immich, Seafile, Koofr, MEGA, and local storage).
- Zero-disk streaming transfers directly through memory.
- Multi-threaded background migrations, interval-based synchronization, and cron-scheduled backups.
- 3-way hash integrity verification and conflict resolution strategies (skip, overwrite, rename).
- Integrated cloud file manager with file previews and thumbnail generation.
- Multi-channel notification delivery (Gotify, ntfy, Telegram, Discord, Email).
- Security with AES-256-GCM encrypted credentials, TOTP 2FA, and audit logging.

## Default Port

- Web UI: `8380`

## OAuth Notes (OneDrive)

OAuth credentials are configured under **Administration → System** (no environment variables required). For OneDrive for Business as well as personal accounts, configure your Microsoft Entra app registration for multitenant + personal accounts; tenants restricting user consent require administrator approval.
