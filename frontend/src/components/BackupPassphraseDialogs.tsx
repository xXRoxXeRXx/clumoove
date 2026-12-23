import { useRef, useState, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';
import { Dialog, DialogHeader } from '@astryxdesign/core/Dialog';
import { changeBackupPassphrase, testBackupPassphrase } from '../api/backups';
import { useToast } from '../contexts/useToast';
import { usePassphraseRequest } from '../hooks/usePassphraseRequest';
import { apiErrorMessage } from '../utils/apiClient';
import { useApiError } from '../utils/apiError';
import { EMPTY_NEW_PASSPHRASE, newPassphraseProblem } from '../utils/passphrase';
import { Button } from './Button';
import { NewPassphraseFields } from './NewPassphraseFields';
import { PassphraseField } from './PassphraseField';

interface PassphraseDialogProps {
  backupId: string;
  onClose: () => void;
}

interface PassphraseFormProps {
  title: string;
  submitLabel: string;
  busy: boolean;
  canSubmit: boolean;
  error: string;
  onSubmit: () => void;
  onClose: () => void;
  children: ReactNode;
}

function PassphraseForm({ title, submitLabel, busy, canSubmit, error, onSubmit, onClose, children }: PassphraseFormProps) {
  const { t } = useTranslation();
  // The outcome of a running request must not go unseen.
  const close = () => { if (!busy) onClose(); };
  return (
    <Dialog isOpen onOpenChange={(open) => { if (!open) close(); }} purpose="form" width={448} maxHeight="90dvh" padding={0}>
      <form
        className="flex max-h-[90dvh] flex-col overflow-hidden"
        onSubmit={(event) => {
          event.preventDefault();
          if (canSubmit && !busy) onSubmit();
        }}
      >
        <DialogHeader title={title} onOpenChange={(open) => { if (!open) close(); }} hasDivider className="shrink-0 p-4" />
        <div className="flex-1 space-y-4 overflow-y-auto p-4">
          {error && <div role="alert"><Banner status="error" title={error} /></div>}
          {children}
        </div>
        <div className="flex items-center justify-end gap-3 border-t border-[var(--color-border)] p-4">
          <Button variant="secondary" size="sm" onClick={close} disabled={busy}>{t('common.cancel')}</Button>
          <Button type="submit" variant="primary" size="sm" loading={busy} disabled={!canSubmit}>{submitLabel}</Button>
        </div>
      </form>
    </Dialog>
  );
}

/** Checks whether a passphrase opens every key of an encrypted backup. */
export function TestPassphraseDialog({ backupId, onClose }: PassphraseDialogProps) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const toast = useToast();
  const { passphrase, error, busy, send, field } = usePassphraseRequest();

  const submit = async () => {
    const opened = await send(
      () => testBackupPassphrase({ backupId, passphrase }),
      (failure) => apiErrorMessage(failure, translateApiError, t('backup.actionFailed')),
    );
    if (!opened) return;
    toast(t('backup.testPassphraseSuccess'), 'success');
    onClose();
  };

  return (
    <PassphraseForm title={t('backup.testPassphrase')} submitLabel={t('backup.testPassphraseSubmit')} busy={busy} canSubmit={passphrase !== ''} error={error} onSubmit={() => void submit()} onClose={onClose}>
      <PassphraseField label={t('backup.passphrase')} hint={t('backup.testPassphraseHint')} {...field} />
    </PassphraseForm>
  );
}

/** Replaces the passphrase of an encrypted backup. */
export function ChangePassphraseDialog({ backupId, onClose }: PassphraseDialogProps) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const toast = useToast();
  const { passphrase, error, busy, send, field } = usePassphraseRequest();
  const [replacement, setReplacement] = useState(EMPTY_NEW_PASSPHRASE);
  const [showProblems, setShowProblems] = useState(false);
  const newRef = useRef<HTMLInputElement>(null);
  const confirmationRef = useRef<HTMLInputElement>(null);

  const submit = async () => {
    const problem = newPassphraseProblem(replacement);
    if (problem) {
      setShowProblems(true);
      (problem === 'tooShort' ? newRef : confirmationRef).current?.focus();
      return;
    }
    const changed = await send(
      () => changeBackupPassphrase({ backupId, currentPassphrase: passphrase, newPassphrase: replacement.passphrase }),
      // Without a definite answer, the server may still have stored the change.
      (failure) => failure.networkError || (failure.status >= 500 && failure.errorCode !== 'BACKUP_PASSPHRASE_BUSY')
        ? t('backup.changePassphraseUnclear')
        : translateApiError(failure.errorCode),
    );
    if (!changed) return;
    toast(t('backup.changePassphraseSuccess'), 'success');
    onClose();
  };

  return (
    <PassphraseForm title={t('backup.changePassphrase')} submitLabel={t('backup.changePassphraseSubmit')} busy={busy} canSubmit={passphrase !== ''} error={error} onSubmit={() => void submit()} onClose={onClose}>
      <Banner status="warning" title={t('backup.changePassphraseLimitsTitle')} description={t('backup.changePassphraseLimits')} />
      <PassphraseField label={t('backup.currentPassphrase')} {...field} />
      <NewPassphraseFields
        value={replacement}
        onChange={setReplacement}
        label={t('backup.newPassphrase')}
        confirmationLabel={t('backup.confirmNewPassphrase')}
        showProblems={showProblems}
        disabled={busy}
        passphraseRef={newRef}
        confirmationRef={confirmationRef}
      />
    </PassphraseForm>
  );
}
