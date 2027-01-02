# Clumoove

Cloud-to-cloud data migration, synchronization, and backup platform, run as a self-hosted instance.

## Language

### Roles

**Operator**:
Whoever runs the Clumoove instance and controls its server, database, and secrets. The operator is not given the means to read stored encrypted backups.
_Avoid_: Host, provider

**Target**:
The storage a backup is written to, including its provider and anyone else with access to it. The target is not trusted with file contents.
_Avoid_: Destination

### Backup

**Backup Repository**:
The set of packs that belongs to exactly one backup job at its target.
_Avoid_: Vault, archive

**Block**:
A piece of a file's contents, and the smallest unit that is deduplicated and restored.
_Avoid_: Chunk

**Pack**:
An immutable object at the target that holds many blocks.
_Avoid_: Bundle, container

**Catalog**:
The record, kept by the Clumoove instance, of file paths and the blocks that make up each file. A backup repository cannot be restored without it or a catalog copy.
_Avoid_: Index, manifest

**Catalog Copy**:
An encrypted copy of the catalog at the target of an encrypted backup, from which another Clumoove instance can restore. The user interface calls it recovery copy.
_Avoid_: Catalog backup, export

**Import**:
A backup taken over from a catalog copy, only to restore from it. It never changes the target.
_Avoid_: Adoption, migration

### Encryption

**Encrypted Backup**:
A backup whose stored file contents can be read only with its passphrase.
_Avoid_: Secure backup, protected backup

**Passphrase**:
The secret that belongs to one encrypted backup and is held only by the user. It cannot be reset.
_Avoid_: Password, recovery key, master key

**Repository Key Pair**:
The pair of keys that belongs to one backup repository. The public key only allows writing, and the private key is protected by the passphrase.
_Avoid_: Master key

**Data Key**:
A random secret that protects the blocks written by one backup run. It can be recovered only with the repository's private key, except from the temporary copy that a running restore keeps.
_Avoid_: Repository key

### Mail

**Mailbox**:
An email account accessed over IMAP, organized into folders containing messages.
_Avoid_: Inbox, mail storage

**Message**:
A single email stored in a mailbox folder in its original RFC 5322 format, together with its received date, flags, keywords, and labels.
_Avoid_: File, mail item

**Catch-up run**:
A manual follow-up pass on a completed mail migration that scans the source mailbox again and transfers only missing messages, without deleting anything or changing the state of messages already at the target. Available until the migration is removed 30 days after completion.
_Avoid_: Delta sync, incremental sync, resync

**Export**:
A one-time migration of a mailbox to a file storage target that saves each message as an unchanged, readable `.eml` file in matching folders, without preserving mailbox state such as read or flagged. Distinct from a catalog copy, which is the encrypted backup recovery file stored alongside a backup repository.
_Avoid_: Mail backup, catalog copy
