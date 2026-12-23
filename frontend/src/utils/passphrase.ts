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
