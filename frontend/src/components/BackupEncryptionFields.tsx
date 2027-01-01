import { useEffect, useId, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';
import { Card } from '@astryxdesign/core/Card';
import { DEFAULT_BACKUP_ENCRYPTION, generatePassphrase, type BackupEncryption } from '../utils/passphrase';
import { Button } from './Button';
import { NewPassphraseFields } from './NewPassphraseFields';
import { Toggle } from './Toggle';
import { ClipboardDocumentIcon, KeyIcon, LockClosedIcon } from './icons';

interface BackupEncryptionFieldsProps {
  value: BackupEncryption;
  onChange: (value: BackupEncryption) => void;
  /** Attempts to create the job with an incomplete entry. Problems are shown after the first one. */
  failedAttempts: number;
  disabled?: boolean;
  /** True when creating a mail backup; discloses readable mail catalog fields. */
  isMailBackup?: boolean;
}

function GeneratedPassphrase({ passphrase }: { passphrase: string }) {
  const { t } = useTranslation();
  const [copyResult, setCopyResult] = useState('');

  const copy = async () => {
    try {
      // Without HTTPS, browsers offer no clipboard.
      await navigator.clipboard.writeText(passphrase);
      setCopyResult(t('backup.passphraseCopied'));
    } catch {
      setCopyResult(t('backup.passphraseCopyFailed'));
    }
  };

  return (
    <div className="space-y-2 rounded-[var(--radius-element)] border border-[var(--color-border)] bg-[var(--color-bg-tertiary)] p-3">
      <p className="text-xs text-[var(--color-text-secondary)]">{t('backup.generatedPassphraseHint')}</p>
      <div className="flex flex-wrap items-center gap-3">
        <span className="select-all break-all text-sm font-semibold text-[var(--color-text-primary)]" translate="no">{passphrase}</span>
        <Button variant="secondary" size="sm" onClick={() => void copy()}>
          <ClipboardDocumentIcon className="size-4" aria-hidden="true" />
          <span>{t('backup.copyPassphrase')}</span>
        </Button>
      </div>
      <p role="status" className="text-xs text-[var(--color-text-secondary)]">{copyResult}</p>
    </div>
  );
}

/** Encryption settings of a new backup. The parent holds the passphrase, in memory only. */
export function BackupEncryptionFields({ value, onChange, failedAttempts, disabled, isMailBackup = false }: BackupEncryptionFieldsProps) {
  const { t } = useTranslation();
  const acknowledgeErrorId = useId();
  const container = useRef<HTMLDivElement>(null);
  const [generated, setGenerated] = useState('');
  const showProblems = failedAttempts > 0;
  const acknowledgeError = showProblems && !value.acknowledged;

  useEffect(() => {
    if (failedAttempts > 0) container.current?.querySelector<HTMLElement>('[aria-invalid="true"]')?.focus();
  }, [failedAttempts]);

  const generate = () => {
    const passphrase = generatePassphrase();
    setGenerated(passphrase);
    onChange({ ...value, passphrase, confirmation: passphrase });
  };

  return (
    <div ref={container}>
      <Card padding={5}>
        <div className="space-y-4">
          <div className="flex items-center gap-2 border-b border-[var(--color-border)] pb-3">
            <LockClosedIcon className="size-4 text-[var(--color-text-primary)]" aria-hidden="true" />
            <h4 className="text-xs font-semibold uppercase tracking-wider text-[var(--color-text-primary)]">{t('backup.encryption')}</h4>
          </div>
          <Toggle
            label={t('backup.encryptBackup')}
            checked={value.enabled}
            disabled={disabled}
            onChange={(enabled) => {
              setGenerated('');
              onChange({ ...DEFAULT_BACKUP_ENCRYPTION, enabled });
            }}
          />
          {value.enabled ? (
            <>
              <p className="max-w-prose text-sm text-[var(--color-text-secondary)]">{t('backup.encryptionHint')}</p>
              <div className="max-w-md space-y-4">
                <Button variant="primary" size="sm" disabled={disabled} onClick={generate}>
                  <KeyIcon className="size-4" aria-hidden="true" />
                  <span>{t('backup.generatePassphrase')}</span>
                </Button>
                <p className="text-xs text-[var(--color-text-secondary)]">{t('backup.generatePassphraseHint')}</p>
                {generated !== '' && generated === value.passphrase && <GeneratedPassphrase key={generated} passphrase={generated} />}
                <NewPassphraseFields
                  value={value}
                  onChange={(entry) => onChange({ ...value, ...entry })}
                  label={t('backup.passphrase')}
                  confirmationLabel={t('backup.repeatPassphrase')}
                  showProblems={showProblems}
                  disabled={disabled}
                />
              </div>
              <div role="note">
                <Banner status="info" title={t('backup.recoveryCopyTitle')} description={t('backup.recoveryCopy')} />
              </div>
              <div className="max-w-prose space-y-1 text-sm text-[var(--color-text-secondary)]">
                <h5 className="font-semibold text-[var(--color-text-primary)]">{t('backup.visibilityTitle')}</h5>
                <ul className="list-disc space-y-1 pl-5">
                  <li>{t(isMailBackup ? 'backup.visibilityTargetMail' : 'backup.visibilityTarget')}</li>
                  <li>{t(isMailBackup ? 'backup.visibilityOperatorMail' : 'backup.visibilityOperator')}</li>
                </ul>
              </div>
              <div className="max-w-prose">
                <label className="flex items-start gap-2 text-sm text-[var(--color-text-primary)]">
                  <input
                    type="checkbox"
                    className="mt-0.5 shrink-0"
                    checked={value.acknowledged}
                    disabled={disabled}
                    aria-required="true"
                    aria-invalid={acknowledgeError || undefined}
                    aria-errormessage={acknowledgeError ? acknowledgeErrorId : undefined}
                    onChange={(event) => onChange({ ...value, acknowledged: event.target.checked })}
                  />
                  <span>{t('backup.acknowledgeLoss')}</span>
                </label>
                {acknowledgeError && <p id={acknowledgeErrorId} role="alert" className="ui-field-error">{t('backup.acknowledgeLossRequired')}</p>}
              </div>
            </>
          ) : (
            <div role="note" className="space-y-3">
              <Banner status="warning" title={t('backup.unencryptedTitle')} description={t('backup.unencryptedHint')} />
              <Banner status="warning" title={t('backup.databaseNeededTitle')} description={t('backup.databaseNeeded')} />
            </div>
          )}
        </div>
      </Card>
    </div>
  );
}
