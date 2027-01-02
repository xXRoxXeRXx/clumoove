# ADR 0002: Encrypted catalog copy at the backup target

- **Status:** Accepted
- **Date:** 2026-12-24
- **Issue:** [#152](https://github.com/xXRoxXeRXx/clumoove/issues/152)
- **Extends:** [ADR 0001](./0001-encrypted-backup-repository-v2.md), which left restores dependent on the database

## Context

The target of an encrypted backup holds only packs. The catalog, the wrapped data keys, and the protected private key
exist only in PostgreSQL. If that database is lost, the user cannot restore, even with the target and the passphrase.

## Decision

Workers store a copy of the catalog at the target of every encrypted (v2) backup. Any Clumoove instance can import it
with access to the target and the passphrase. [Catalog Copies](../02-backend.md#catalog-copies) describes the format.

### Contents and encryption

- The copy holds what a restore needs: visible, undamaged snapshots, their file list, the block and pack locators, and
  the wrapped data keys. For mail backups, it also holds the `mails` resource type and all recorded mail fields (folder,
  mailbox, `UIDVALIDITY`, `UID`, received and sent dates, flags, keywords, labels, message ID, subject, and sender). It
  holds no connection data.
- It is encrypted with a random key that is wrapped with the repository's public key, so workers write it without the
  passphrase. Only the protected private key, its Argon2id parameters, and the catalog copy header version are readable.
- File backups use catalog copy version 1, keeping pre-existing copies importable. Mail backups use catalog copy version 2
  so that older instances that only know version 1 refuse the copy via the existing header version check instead of
  importing it incompletely as a file backup. **Limits:** the version number is readable by the target, pack format v2
  itself is unchanged, and repository discovery only checks for `.catalog` files so refusal happens when starting the
  import rather than during search.
- **The public key is left out on purpose.** Whoever knows it could forge a catalog and matching blocks. An import
  derives it from the private key.

### Storing the protected private key at the target

- Whoever can read the target can now guess the passphrase offline, without rate limits. Before, that took a copy of the
  database. This is the price of restoring with the passphrase alone, and it is accepted and documented.
- To compensate, the generator is the recommended way to set a passphrase, and new passphrases that are obviously weak
  (only digits, few different characters, a repeated text) are rejected. The minimum stays at 12 characters.

### Updating

- A new copy is stored after every run, after retention and compaction, and after a passphrase change. Existing
  encrypted jobs get their first copy after the upgrade without any action.
- Packs are deleted only after a copy that no longer needs them was stored and read back.
- Copies have increasing sequence numbers. The target keeps the last two, in case the newest is damaged. After a passphrase
  change, copies that accept the old passphrase are deleted, and a job stays marked until that has succeeded.
- A copy with unchanged contents is not stored again, so a target that refuses deletions does not fill up.
- A catalog above the size limit of an import loses its oldest snapshots in the copy, which the user can see. A copy that
  no instance could import would be worse.

### Importing

- An import is **restore-only**. It never writes to or deletes from the target, because the original instance may
  still use the repository. Running, editing, and changing the passphrase are not possible, and deleting the import
  removes only its rows.
- An import is possible on every instance, also next to the job that writes to the repository and for other users of its
  instance. A restore must not depend on what an instance knows. Each user can import a repository once.
- The contents of a copy are untrusted, since a user can create one. Every row gets a new ID and belongs to the
  importing job, references are positions within the copy, and pack paths are derived from checksums. Records are limited in
  size, and all imports of a user together to 4 GiB of catalog, because all users share the database.
- The API opens the private key and passes on only the keys of the copies, encrypted with `ENCRYPTION_SECRET_KEY`. A worker
  then reads the catalog. The keys are deleted when the import ends.

## Alternatives considered

- **A recovery file that the user downloads:** keeps the private key away from the target, but is one more thing to
  lose, and most users would not have it when they need it.
- **Continuing the backup on the importing instance:** two instances could then delete each other's packs.
- **Copies for v1 repositories:** would reveal file names to a target that today sees only contents.

## Consequences

- Restoring an encrypted backup no longer depends on the database. Unencrypted backups still do.
- The passphrase carries more weight, also for existing jobs whose passphrase was chosen under the old rules.
- A target that keeps deleted files or old versions may still hold copies that accept an old passphrase.
- An attacker who can write to the target can put back an older copy. The import cannot detect that.
- The older of the two copies can refer to packs that were deleted since. Restoring those files then fails.
