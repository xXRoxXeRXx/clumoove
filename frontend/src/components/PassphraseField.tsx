import { useState, type ComponentProps, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Field } from './Field';
import { EyeIcon, EyeSlashIcon } from './icons';

type PassphraseInputProps = Omit<ComponentProps<'input'>, 'type' | 'value' | 'onChange' | 'className'> & {
  value: string;
  onChange: (value: string) => void;
};

type PassphraseFieldProps = PassphraseInputProps & {
  label: ReactNode;
  hint?: ReactNode;
  error?: ReactNode;
};

function PassphraseInput({ value, onChange, ...input }: PassphraseInputProps) {
  const { t } = useTranslation();
  const [visible, setVisible] = useState(false);
  const toggleLabel = t(visible ? 'backup.hidePassphrase' : 'backup.showPassphrase');
  const ToggleIcon = visible ? EyeSlashIcon : EyeIcon;
  return (
    <div className="relative">
      <input
        // Browsers must not offer to save it: a stored passphrase would be another copy.
        autoComplete="off"
        autoCapitalize="none"
        autoCorrect="off"
        spellCheck={false}
        {...input}
        type={visible ? 'text' : 'password'}
        value={value}
        onChange={(event) => onChange(event.target.value)}
        className="ui-input w-full py-2 pl-3 pr-10"
      />
      <button
        type="button"
        onClick={() => setVisible(!visible)}
        className="absolute inset-y-0 right-0 flex items-center px-3 text-[var(--color-text-secondary)] transition-colors hover:text-[var(--color-text-primary)]"
        aria-label={toggleLabel}
        title={toggleLabel}
      >
        <ToggleIcon className="size-4" aria-hidden="true" />
      </button>
    </div>
  );
}

/** Labelled input for the passphrase of an encrypted backup. The parent holds the value and clears it. */
export function PassphraseField({ label, hint, error, ...input }: PassphraseFieldProps) {
  return <Field label={label} hint={hint} error={error}><PassphraseInput {...input} /></Field>;
}
