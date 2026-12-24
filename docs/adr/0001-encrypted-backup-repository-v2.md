# ADR 0001: Encrypted backup repository format (v2)

- **Status:** Accepted
- **Date:** 2026-12-23
- **Issue:** [#146](https://github.com/xXRoxXeRXx/clumoove/issues/146)
- **Follow-up:** [#151](https://github.com/xXRoxXeRXx/clumoove/issues/151) tracks the v2 work

## Context

Repository format v1 stores file blocks in plaintext and protects them with SHA-256 integrity hashes only.
Confidentiality therefore depends on the backup target.

## Decision

Build v2 with one key pair per repository. The server keeps the public key and can therefore encrypt scheduled
backups unattended. The private key is protected by a passphrase that only the user holds.

This protects stored backup contents from the target and, except during a restore, from the Clumoove operator.
It does not hide everything from the operator:

- The worker reads source files in plaintext, and the server stores the source credentials.
- File paths and content hashes stay readable in the PostgreSQL catalog.
- An operator who modifies the software can capture new data or an entered passphrase.

New backup jobs are encrypted by default. Users can deliberately opt out and get a v1 repository with the existing
warning. Jobs created before v2 existed stay on v1.

The following rules define v2. [Pack Format](../02-backend.md#pack-format) and
[Backup Keys](../02-backend.md#backup-keys) describe the resulting layout and parameters.

### Encryption

- Encrypt each block separately with an AEAD (AES-256-GCM, as used elsewhere). Restores use range requests to
  read single blocks, so encrypting whole packs would break them.
- Bind the repository ID, format version, and block identity as associated data, so blocks cannot be swapped
  within or between repositories.
- Do not write plaintext SHA-256 block hashes to the pack, as v1 does. They let a reader of the target confirm
  that a known block is present. Use a random block identifier instead. A keyed hash would need a key on the
  server and adds nothing, because deduplication uses the catalog.
- Block sizes, pack sizes, and change timing remain visible to the target. Accept and document this; v2 does not
  pad blocks.

### Key management and recovery

- Generate a random key pair for each repository. Store the private key only in a form encrypted with a key derived
  from the passphrase (Argon2id).
- Encrypt the new blocks of each run with a random data key. Store that key only wrapped with the repository's public
  key (HPKE, RFC 9180), before the first pack is uploaded, and drop the plaintext key when the run ends. A run that
  is repeated after a crash uses a new data key.
- Process the passphrase on the server, in memory only. Never store or log it. Handling it in the browser would add
  a crypto dependency for little gain, because the operator also serves the web app.
- Require at least 12 characters, offer a generator, and rate-limit attempts per user. Limit simultaneous key
  derivations per API process, because each one takes 64 MiB.
- Changing the passphrase requires the current one and only re-encrypts the private key. Older database copies stay
  readable with the old passphrase, so a suspected compromise calls for a new backup job.
- For a restore, unwrap only the data keys that the selected files need. Keep them in the database until the run
  ends, encrypted with `ENCRYPTION_SECRET_KEY`, so that the run survives a worker restart. Delete them on success,
  failure, cancellation, and deactivation of the user. Never persist the passphrase or the plaintext private key.
- Apart from that temporary copy, do not use `ENCRYPTION_SECRET_KEY` to protect block keys. Never use
  `JWT_SECRET_KEY` for any of this.
- A lost passphrase makes the backup permanently unreadable. There is no reset and no admin override. Users must
  acknowledge this when they create the job.
- A wrong passphrase stops a restore before it starts and never marks packs or snapshots as damaged.
- Restores still need the PostgreSQL catalog, so operators must back up the database. An encrypted catalog copy at the
  target is separate follow-up work, since decided in [ADR 0002](./0002-encrypted-catalog-copy.md).
- `ENCRYPTION_SECRET_KEY` is not needed to decrypt v2 contents. It does protect the provider credentials stored in the
  backup job, though. After it is lost or replaced, restores from targets that need credentials fail until the user
  assigns a saved connection with the credentials to the job again.

### Deduplication

- Deduplication is already scoped to one backup job through the `backup_blocks` catalog, so it can continue
  with random nonces. Convergent encryption is not needed and should be avoided because it leaks equality.
- Compaction runs without the private key, so it copies the ciphertext of live blocks together with the nonce and
  the data key reference. Associated data must therefore not include the pack.

### Verification

- Decrypt and check every new pack once after upload, while the run still holds its data key.
- Later repository verification compares checksums only, and in `METADATA` mode only existence and size. A checksum
  match proves that packs are unchanged, not that the user still has the right passphrase, and the UI must say so.
- Offer a passphrase test that checks, without downloading packs, that the passphrase opens every data key.
- A full verification that decrypts existing packs is out of scope.

### Compatibility with v1

- Existing jobs stay on v1 and remain readable, verifiable, and restorable. Select the reader by the job's
  recorded format version, never by falling back after a failed v2 read, which would allow a downgrade.
- Do not mix formats in one repository or convert in place. Moving to v2 means creating a new backup job.
- Record the format version and key reference in the catalog, and widen the `backup_blocks.payload_length`
  limit, which equalled the plaintext block size in v1 and left no room for nonce and tag. Update both
  `db/schema.sql` and `InitDB()`.
- Put a v2 marker at the path where v1 workers look for `format-v1.json`, so that their backup runs stop instead of
  writing plaintext packs into a v2 repository. The marker is written by the first run, so it does not protect a new
  job whose first run is taken by an old worker. All workers must be upgraded together, and rolling back is
  unsupported once a v2 job exists: an old worker's verification would mark v2 packs as damaged, and it could start a
  new v2 repository in plaintext.

## Alternatives considered

- **Server-wrapped data key:** the simplest way to support schedules, but the operator could read every stored
  backup, and losing the server secret would make them unreadable.
- **Passphrase entered for every run:** keeps the key away from the server, but rules out scheduled backups.
- **Mandatory encryption:** would force every user to manage a passphrase, even for a target they control.
- **Encrypt whole packs:** simpler framing, but incompatible with block-level range reads.

## Consequences

- Users with v1 jobs who need confidentiality from the target must create a new job, choose a trusted target, or
  encrypt files before backup.
- A v2 backup is only as recoverable as the user's passphrase and the operator's copy of the database.
- While a restore runs, the operator can read the data keys it uses. A database copy made during that time contains
  them too, encrypted with `ENCRYPTION_SECRET_KEY`.
- A pack that was uploaded but not recorded, because the worker stopped in between, stays at the target. Its checksum
  never recurs, since every encryption uses new random values, and deleting the job does not remove it.
- The server cannot decrypt stored blocks on its own, so unattended verification is limited to checksums.
