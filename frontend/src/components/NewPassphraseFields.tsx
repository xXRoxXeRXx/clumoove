import type { ReactNode, Ref } from 'react';
import { useTranslation } from 'react-i18next';
import { MIN_PASSPHRASE_LENGTH, newPassphraseProblem, type NewPassphrase } from '../utils/passphrase';
import { PassphraseField } from './PassphraseField';

interface NewPassphraseFieldsProps {
  value: NewPassphrase;
  onChange: (value: NewPassphrase) => void;
  label: ReactNode;
  confirmationLabel: ReactNode;
  /** Set after the first attempt to submit, so that nobody is corrected while typing. */
  showProblems: boolean;
  disabled?: boolean;
  passphraseRef?: Ref<HTMLInputElement>;
  confirmationRef?: Ref<HTMLInputElement>;
}

/** Two entries for a new backup passphrase. The parent holds the value, checks it with newPassphraseProblem and clears it. */
export function NewPassphraseFields({ value, onChange, label, confirmationLabel, showProblems, disabled, passphraseRef, confirmationRef }: NewPassphraseFieldsProps) {
  const { t } = useTranslation();
  const problem = showProblems ? newPassphraseProblem(value) : null;
  return (
    <>
      <PassphraseField
        ref={passphraseRef}
        label={label}
        hint={problem === 'tooShort' || problem === 'tooSimple' ? undefined : t('backup.passphraseMinLength', { min: MIN_PASSPHRASE_LENGTH })}
        error={problem === 'tooShort' ? t('backup.passphraseMinLength', { min: MIN_PASSPHRASE_LENGTH }) : problem === 'tooSimple' && t('errors.BACKUP_PASSPHRASE_TOO_SIMPLE')}
        value={value.passphrase}
        onChange={(passphrase) => onChange({ ...value, passphrase })}
        disabled={disabled}
      />
      <PassphraseField
        ref={confirmationRef}
        label={confirmationLabel}
        error={problem === 'mismatch' && t('backup.passphraseMismatch')}
        value={value.confirmation}
        onChange={(confirmation) => onChange({ ...value, confirmation })}
        disabled={disabled}
      />
    </>
  );
}
