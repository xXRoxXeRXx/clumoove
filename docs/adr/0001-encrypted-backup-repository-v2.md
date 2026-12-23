# ADR 0001: Encrypted backup repository format (v2)

- **Status:** Accepted
- **Date:** 2026-12-23
- **Issue:** [#146](https://github.com/xXRoxXeRXx/clumoove/issues/146)
- **Follow-up:** [#151](https://github.com/xXRoxXeRXx/clumoove/issues/151) tracks the v2 work

## Context

Repository format v1 (`backend/internal/backuprepo`) stores file blocks in plaintext and protects them with
SHA-256 integrity hashes only. Confidentiality therefore depends on the backup target.

## Decision

Keep v1 as the only format for now and state its limits in the docs and the backup setup form. Defer v2 until
the key recovery model below is settled. Encryption without a recovery path would turn a lost key into a lost
backup, which is a worse failure for a backup product than the documented v1 limitation.

When v2 is built, it should meet these requirements.

### Encryption

- Encrypt each block separately with an AEAD (AES-256-GCM, as used elsewhere). Restores use range requests to
  read single blocks, so encrypting whole packs would break them.
- Bind the repository ID, format version, and block identity as associated data, so blocks cannot be swapped
  within or between repositories.
- Do not write plaintext SHA-256 block hashes to the pack, as v1 does. They let a reader of the target confirm
  that a known block is present. Use a keyed identifier (HMAC) instead.
- Block sizes, pack sizes, and change timing remain visible to the target. Document this.

### Key management and recovery

- Give each repository a random data key, wrapped by a separate key. Changing the wrapping key then does not
  require rewriting packs.
- Do not encrypt blocks directly with `ENCRYPTION_SECRET_KEY`, and never derive anything from `JWT_SECRET_KEY`.
- **Open:** who holds the recovery secret. A server-wrapped key supports unattended scheduled backups and
  protects against the target, but not against the Clumoove operator. A user-held recovery key additionally
  survives loss of the server key, but needs export and confirmation steps in the UI.
- Restores already depend on the PostgreSQL catalog for paths and block mapping. A recovery key alone is not
  enough for disaster recovery without a catalog backup or export.

### Deduplication

- Deduplication is already scoped to one backup job through the `backup_blocks` catalog, so it can continue
  with random nonces. Convergent encryption is not needed and should be avoided because it leaks equality.
- Compaction must re-encrypt live blocks or copy their ciphertext together with the nonce.

### Compatibility with v1

- Existing jobs stay on v1 and remain readable, verifiable, and restorable. Select the reader by the job's
  recorded format version, never by falling back after a failed v2 read, which would allow a downgrade.
- Do not mix formats in one repository or convert in place. Moving to v2 means creating a new backup job.
- Record the format version and key reference in the catalog, and widen the `backup_blocks.payload_length`
  limit, which currently equals the plaintext block size and leaves no room for nonce and tag. Update both
  `db/schema.sql` and `InitDB()`.

## Alternatives considered

- **Build v2 now with a key derived from the server secret:** smallest change, but losing or replacing that
  secret would make every backup unreadable.
- **Encrypt whole packs:** simpler framing, but incompatible with block-level range reads.

## Consequences

- Users who need confidentiality from the target must choose a trusted target or encrypt files before backup.
- Revisit this decision once the recovery-secret question is answered.
