# Clumoove - TrueNAS SCALE Packaging & Deployment Guide

This directory contains deployment files and official catalog manifests for running **Clumoove** on **TrueNAS SCALE** (Electric Eel 24.10 and newer).

---

## Directory Overview

- `docker-compose.yml`: Ready-to-use Docker Compose configuration for TrueNAS SCALE's **Install via YAML / Custom App** feature.
- `community-app/`: Pre-packaged manifest folder ready to be submitted to the official [truenas/apps](https://github.com/truenas/apps) catalog (`ix-dev/community/clumoove`).
  - `app.yaml`: Metadata for catalog display and versioning.
  - `ix_values.yaml`: Static container image definitions and constants.
  - `questions.yaml`: UI configuration schema for the TrueNAS app install wizard.
  - `templates/docker-compose.yaml`: Jinja2 template processed by TrueNAS library.
  - `templates/test_values/basic-values.yaml`: CI test specification.
- `icon.png`, `icon.svg`, `screenshot-*.png`: Assets for catalog presentation.

---

## Option 1: Direct Installation via TrueNAS SCALE UI (Custom App)

TrueNAS SCALE 24.10+ provides native Docker Compose support.

### 1. Dataset Preparation

Create datasets on your TrueNAS pool (for example under `/mnt/tank/apps/clumoove`):

- `/mnt/tank/apps/clumoove/postgres` (Database)
- `/mnt/tank/apps/clumoove/redis` (Queue)
- `/mnt/tank/apps/clumoove/storage` (Local migration sandbox)

### 2. Deployment in TrueNAS Web UI

1. Open the TrueNAS SCALE Web UI and navigate to **Apps**.
2. Click the three dots (top right) and select **Install via YAML** (or **Custom App**).
3. Paste the contents of [docker-compose.yml](./docker-compose.yml).
4. Configure your environment variables and dataset paths:
   - `ENCRYPTION_SECRET_KEY` (required): A secure 32+ character random string, e.g. from `openssl rand -hex 32`.
   - `JWT_SECRET_KEY` (required): A different secure 32+ character random string.
   - `DB_PASSWORD` (required): Strong database password. Use letters and digits only, because it is part of a URL.
   - `REDIS_PASSWORD` (required): Strong Redis password, with the same character limits.
   - `POSTGRES_DATA_PATH`: `/mnt/tank/apps/clumoove/postgres`
   - `REDIS_DATA_PATH`: `/mnt/tank/apps/clumoove/redis`
   - `STORAGE_DATA_PATH`: `/mnt/tank/apps/clumoove/storage`
5. Click **Save / Install**.
6. Access the Clumoove Web UI at `http://<truenas-ip>:8380`.

### Upgrading an installation that used the old defaults

Earlier versions of `docker-compose.yml` fell back to publicly known secrets. If you never set your own values:

- **`JWT_SECRET_KEY`**: set a new random value. Users only have to sign in again.
- **`REDIS_PASSWORD`**: set a new random value.
- **`DB_PASSWORD`**: an existing database keeps its old password (`clumoove_secure_password`). Either set that value, or first run `ALTER ROLE clumoove PASSWORD '<new password>'` in the database container and then set the new one.
- **`ENCRYPTION_SECRET_KEY`**: stored credentials can only be read with the key that encrypted them (`clumoove_32_byte_aes_encryption_key_default`). Keep that value to keep them working. To move to a private key, set a new one and re-enter every stored credential: connection profiles, migrations, sync, backup and restore jobs, SMTP, OAuth client secrets and notification channels. Users with 2FA must have it reset. There is no automatic re-encryption yet.

The API port is no longer published. Use the web UI port, which also serves `/api`.

---

## Option 2: Submitting to the Official TrueNAS Apps Catalog

To have Clumoove listed in the official TrueNAS App Center:

### 1. Fork and Clone `truenas/apps`

```bash
git clone https://github.com/<your-username>/apps.git
cd apps
git checkout -b add-clumoove
```

### 2. Copy the Community App Files

Copy the contents of `deploy/truenas/community-app/` into `ix-dev/community/clumoove/`:

```bash
mkdir -p ix-dev/community/clumoove
cp -r /path/to/clumoove/deploy/truenas/community-app/* ix-dev/community/clumoove/
```

### 3. Run CI Validation

In the `apps` repository, execute the TrueNAS CI validation script:

```bash
# Using python directly:
python3 .github/scripts/ci.py --train community --app clumoove

# Or using devbox:
devbox shell
python3 .github/scripts/ci.py --train community --app clumoove
```

### 4. Create Pull Request

1. Commit and push the changes to your fork.
2. Open a Pull Request against `truenas/apps:master`.
3. In the PR description, attach `icon.png` and screenshots so TrueNAS maintainers can publish them to `media.sys.truenas.net`.
4. Once merged, Clumoove will automatically appear in TrueNAS SCALE's **Discover Apps** list.

---

## OAuth Provider Notes (OneDrive Personal & Business)

OAuth client credentials are managed inside the Clumoove UI under **Administration → System** (no extra TrueNAS environment variables are needed). To support both personal OneDrive and Microsoft 365 work/school accounts, set your Microsoft Entra app registration once to **Accounts in any organizational directory and personal Microsoft accounts** (multitenant + personal). Tenants that block user consent require administrator approval for `Files.ReadWrite.All`; sovereign clouds are unsupported.
