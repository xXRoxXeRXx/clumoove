/** The backend enforces the same minimum for new passphrases. */
export const MIN_PASSPHRASE_LENGTH = 12;

export type NewPassphrase = { passphrase: string; confirmation: string };

export const EMPTY_NEW_PASSPHRASE: NewPassphrase = { passphrase: '', confirmation: '' };

/** The backend enforces the same number of different characters for new passphrases. */
const MIN_DIFFERENT_CHARACTERS = 6;

/** Finds what a guesser tries first, with the rules of the backend: only digits, few different characters, or a repeated text. */
function isTooSimple(characters: string[]): boolean {
  if (characters.every((character) => character >= '0' && character <= '9')) return true;
  if (new Set(characters).size < MIN_DIFFERENT_CHARACTERS) return true;
  for (let period = 1; period <= characters.length / 2; period += 1) {
    if (characters.length % period === 0 && characters.every((character, index) => index < period || character === characters[index - period])) return true;
  }
  return false;
}

/**
 * Checks a new passphrase that was entered twice. Characters are counted after
 * NFC normalization and as code points, as in the backend.
 */
export function newPassphraseProblem({ passphrase, confirmation }: NewPassphrase): 'tooShort' | 'tooSimple' | 'mismatch' | null {
  const characters = Array.from(passphrase.normalize('NFC'));
  if (characters.length < MIN_PASSPHRASE_LENGTH) return 'tooShort';
  if (isTooSimple(characters)) return 'tooSimple';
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
