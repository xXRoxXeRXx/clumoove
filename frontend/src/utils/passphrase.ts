/** The backend enforces the same minimum for new passphrases. */
export const MIN_PASSPHRASE_LENGTH = 12;

export type NewPassphrase = { passphrase: string; confirmation: string };

export const EMPTY_NEW_PASSPHRASE: NewPassphrase = { passphrase: '', confirmation: '' };

/**
 * Checks a new passphrase that was entered twice. Characters are counted after
 * NFC normalization and as code points, as in the backend.
 */
export function newPassphraseProblem({ passphrase, confirmation }: NewPassphrase): 'tooShort' | 'mismatch' | null {
  if (Array.from(passphrase.normalize('NFC')).length < MIN_PASSPHRASE_LENGTH) return 'tooShort';
  return passphrase === confirmation ? null : 'mismatch';
}

/** What the setup form states about the encryption of a new backup. */
export type BackupEncryption = NewPassphrase & { enabled: boolean; acknowledged: boolean };

export const DEFAULT_BACKUP_ENCRYPTION: BackupEncryption = { ...EMPTY_NEW_PASSPHRASE, enabled: true, acknowledged: false };

export function isBackupEncryptionComplete(encryption: BackupEncryption): boolean {
  return !encryption.enabled || (newPassphraseProblem(encryption) === null && encryption.acknowledged);
}

/** Without l, o, 0 and 1, which are easily confused. 256 is a multiple of 32, so the remainder of a random byte is unbiased. */
const PASSPHRASE_CHARACTERS = 'abcdefghijkmnpqrstuvwxyz23456789';

/** Generates 25 random characters (125 bits) in groups of five. */
export function generatePassphrase(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(25));
  const characters = Array.from(bytes, (byte) => PASSPHRASE_CHARACTERS[byte % PASSPHRASE_CHARACTERS.length]).join('');
  return characters.match(/.{5}/g)!.join('-');
}
