import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { cancelBackupVerify, listBackupVerifies, startBackupVerify, type BackupVerifyPayload } from '../api/backups';
import { useApiError } from '../utils/apiError';
import { usePolling } from './usePolling';

export type BackupVerify = {
  id: string;
  state: string;
  verify_mode: string;
  byte_budget: number | null;
  processed_bytes: number;
  total_packs: number;
  checked_packs: number;
  missing_packs: number;
  damaged_packs: number;
};

export function isVerifyActive(verify: BackupVerify): boolean {
  return ['PENDING', 'RUNNING', 'RETRY_WAIT', 'CANCELLING'].includes(verify.state);
}

export interface UseBackupVerificationOptions {
  jobID: string;
  /** Receives a translated message, or an empty string when a new attempt starts. */
  onError: (message: string) => void;
}

/** Owns the repository checks of a backup: the form, the list and its updates while a check is active. */
export function useBackupVerification({ jobID, onError }: UseBackupVerificationOptions) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const [mode, setMode] = useState('METADATA');
  const [budgetMiB, setBudgetMiB] = useState(64);
  const [fullConfirmed, setFullConfirmed] = useState(false);
  const [verifies, setVerifies] = useState<BackupVerify[]>([]);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    let disposed = false;
    void listBackupVerifies<BackupVerify>({ backupId: jobID })
      .then((result) => { if (!disposed && result.ok !== false) setVerifies(result.data || []); });
    return () => { disposed = true; };
  }, [jobID]);

  usePolling({
    id: verifies.some(isVerifyActive) ? jobID : null,
    intervalMs: 3000,
    load: () => listBackupVerifies<BackupVerify>({ backupId: jobID }),
    onData: (data) => setVerifies(data || []),
  });

  const reload = async () => {
    const result = await listBackupVerifies<BackupVerify>({ backupId: jobID });
    if (result.ok !== false) setVerifies(result.data || []);
  };

  const canStart = !busy && (mode !== 'FULL' || fullConfirmed);

  const start = async () => {
    if (!canStart) return;
    setBusy(true);
    onError('');
    try {
      const payload: BackupVerifyPayload = { mode };
      if (mode === 'BUDGETED') payload.byte_budget = budgetMiB * 1024 * 1024;
      if (mode === 'FULL') payload.confirm_full = true;
      const result = await startBackupVerify({ backupId: jobID, payload });
      if (result.ok === false) { onError(translateApiError(result.errorCode)); return; }
      await reload();
    } catch { onError(t('backup.verifyFailed')); } finally { setBusy(false); }
  };

  const cancel = async (verifyID: string) => {
    setBusy(true);
    try {
      const result = await cancelBackupVerify({ backupId: jobID, verifyId: verifyID });
      if (result.ok === false) { onError(translateApiError(result.errorCode)); return; }
      await reload();
    } catch { onError(t('backup.verifyFailed')); } finally { setBusy(false); }
  };

  return { mode, setMode, budgetMiB, setBudgetMiB, fullConfirmed, setFullConfirmed, verifies, busy, canStart, start, cancel };
}
