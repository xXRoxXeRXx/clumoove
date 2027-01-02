import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  cancelRestorePreview,
  cancelRestoreRun,
  consumeRestorePreview,
  createRestorePreview,
  downloadRestoreReport,
  getRestorePreview,
  getRestoreRun,
  listRestoreMailFolders,
  listRestoreRunItems,
  listRestoreRuns,
} from '../api/backups';
import type { MailFolder } from '../api/migrations';
import { listConnectionProfiles } from '../api/profiles';
import { isMailProvider } from '../types';
import { apiResponseError } from '../utils/apiClient';
import { useApiError } from '../utils/apiError';
import { usePassphraseRequest } from './usePassphraseRequest';
import { usePolling } from './usePolling';

export type RestorePreview = {
  id: string;
  status: string;
  total_files: number;
  total_directories: number;
  total_bytes: number;
  existing_file_conflicts: number;
  mergeable_directories: number;
  type_conflicts: number;
  unavailable_items: number;
  expected_skips: number;
  expected_renames: number;
  metadata_warnings: number;
  conflict_examples: Array<{ path: string; outcome: string }>;
};

export type RestoreRun = {
  id: string;
  status: string;
  total_files: number;
  processed_files: number;
  total_bytes: number;
  processed_bytes: number;
  failed_files: number;
  resume_after?: string | null;
};

export type RestoreItem = {
  id: string;
  snapshot_relative_path: string;
  target_path: string;
  status: string;
  verification_kind: string | null;
  error_code: string | null;
};

const POLL_INTERVAL_MS = 1500;

const initialForm = {
  targetMode: 'profile' as 'profile' | 'direct',
  targetProfileID: '',
  directProvider: 'nextcloud',
  directURL: '',
  directUsername: '',
  directPassword: '',
  directRefreshToken: '',
  mailRestoreMode: 'dated' as 'dated' | 'original',
  targetRoot: '/',
  strategy: 'RENAME',
  threads: 8,
  bandwidthMbps: 0,
};

export type RestoreForm = typeof initialForm;

export function isRestoreFinished(run: RestoreRun): boolean {
  return ['COMPLETED', 'PARTIAL', 'FAILED', 'CANCELLED'].includes(run.status);
}

function formatLocalISODate(now: Date = new Date()): string {
  const y = now.getFullYear();
  const m = String(now.getMonth() + 1).padStart(2, '0');
  const d = String(now.getDate()).padStart(2, '0');
  return `${y}-${m}-${d}`;
}

export interface UseSnapshotRestoreOptions {
  jobID: string;
  /** Starting a restore of an encrypted backup needs its passphrase. */
  encrypted: boolean;
  /** Mail backups restore into mailbox targets with a dated folder and SKIP strategy by default. */
  isMailBackup?: boolean;
  /** Receives a translated message, or an empty string when a new attempt starts. */
  onError: (message: string) => void;
}

/** Owns restoring from a snapshot: the dialog, its preview, the started run and the restore history. */
export function useSnapshotRestore({ jobID, encrypted, isMailBackup = false, onError }: UseSnapshotRestoreOptions) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const { passphrase, error: startError, busy: starting, send, clear: clearPassphrase, field: passphraseField } = usePassphraseRequest();
  const [open, setOpen] = useState(false);
  const [profiles, setProfiles] = useState<Array<{ id: string; name: string; provider: string }>>([]);
  const [form, setForm] = useState<RestoreForm>(() => (
    isMailBackup
      ? {
          ...initialForm,
          directProvider: 'imap',
          targetRoot: `/${t('backup.restoreDefaultMailFolder', { date: formatLocalISODate() })}`,
          strategy: 'SKIP',
          threads: 4,
        }
      : initialForm
  ));
  const [preview, setPreview] = useState<RestorePreview | null>(null);
  const [previewLoading, setPreviewLoading] = useState(false);
  const [mailSourceFolders, setMailSourceFolders] = useState<MailFolder[]>([]);
  const [mailTargetFolders, setMailTargetFolders] = useState<MailFolder[]>([]);
  const [mailMapping, setMailMapping] = useState<Record<string, string>>({});
  const [mailFoldersLoading, setMailFoldersLoading] = useState(false);
  const [mailFoldersError, setMailFoldersError] = useState('');
  const [run, setRun] = useState<RestoreRun | null>(null);
  const [history, setHistory] = useState<RestoreRun[]>([]);
  const [items, setItems] = useState<RestoreItem[]>([]);
  const [itemsRunID, setItemsRunID] = useState('');

  useEffect(() => {
    let disposed = false;
    void listRestoreRuns<RestoreRun>()
      .then((result) => { if (!disposed && result.ok !== false) setHistory(result.data || []); });
    return () => { disposed = true; };
  }, []);

  useEffect(() => {
    if (!open || profiles.length > 0) return;
    void listConnectionProfiles()
      .then((result) => result.ok !== false && setProfiles((result.data?.profiles || []).filter((profile) => (
        isMailBackup
          ? isMailProvider(profile.provider)
          : profile.provider !== 'immich' && !isMailProvider(profile.provider)
      ))));
  }, [profiles.length, open, isMailBackup]);

  usePolling({
    id: history.some((entry) => !isRestoreFinished(entry)) ? 'history' : null,
    intervalMs: POLL_INTERVAL_MS,
    load: () => listRestoreRuns<RestoreRun>(),
    onData: (data) => setHistory(data || []),
  });

  const previewID = preview?.id ?? '';
  usePolling({
    id: preview && ['QUEUED', 'RUNNING'].includes(preview.status) ? previewID : null,
    intervalMs: POLL_INTERVAL_MS,
    load: () => getRestorePreview<RestorePreview>({ previewId: previewID }),
    onData: (data) => { if (data) setPreview(data); },
  });

  const runID = run?.id ?? '';
  usePolling({
    id: run && !isRestoreFinished(run) ? runID : null,
    intervalMs: POLL_INTERVAL_MS,
    load: () => getRestoreRun<RestoreRun>({ runId: runID }),
    onData: (data) => { if (data) setRun(data); },
  });

  const updateForm = (changes: Partial<RestoreForm>) => setForm((current) => ({ ...current, ...changes }));

  const changeOpen = (nextOpen: boolean) => {
    // The outcome of a running start must not go unseen.
    if (starting) return;
    clearPassphrase();
    onError('');
    setOpen(nextOpen);
  };

  const targetReady = form.targetMode === 'profile'
    ? Boolean(form.targetProfileID)
    : Boolean(form.directPassword) || form.directProvider === 'local';

  const buildTargetPayload = () => (
    form.targetMode === 'profile'
      ? { target_profile_id: form.targetProfileID }
      : {
          target_provider: form.directProvider,
          target_url: form.directURL,
          target_username: form.directUsername,
          target_password: form.directPassword,
          target_refresh_token: form.directRefreshToken,
        }
  );

  const loadMailFolders = async (snapshotID: string, selectedPaths: string[]) => {
    if (!isMailBackup || !targetReady) return;
    setMailFoldersLoading(true);
    setMailFoldersError('');
    try {
      const result = await listRestoreMailFolders({
        backupId: jobID,
        snapshotId: snapshotID,
        payload: {
          ...buildTargetPayload(),
          selected_paths: selectedPaths,
        },
      });
      if (result.ok === false) {
        setMailFoldersError(translateApiError(result.errorCode));
        return;
      }
      if (!result.data?.success) {
        setMailFoldersError(translateApiError(result.data?.error_code));
        return;
      }
      setMailSourceFolders(result.data.source_folders || []);
      setMailTargetFolders(result.data.target_folders || []);
      setMailMapping(result.data.default_mapping || {});
    } catch {
      setMailFoldersError(t('backup.restoreFailed'));
    } finally {
      setMailFoldersLoading(false);
    }
  };

  const updateMailMapping = (sourcePath: string, targetPath: string) => {
    setMailMapping((current) => ({ ...current, [sourcePath]: targetPath }));
  };

  const createPreview = async (snapshotID: string, selectedPaths: string[]) => {
    if (selectedPaths.length === 0 || !targetReady) return;
    setPreviewLoading(true);
    onError('');
    try {
      const isOriginalFolders = isMailBackup && form.mailRestoreMode === 'original';
      const result = await createRestorePreview({
        backupId: jobID,
        snapshotId: snapshotID,
        payload: {
          ...buildTargetPayload(),
          selected_paths: selectedPaths,
          target_root: isOriginalFolders ? '/' : form.targetRoot,
          ...(isOriginalFolders && Object.keys(mailMapping).length > 0 ? { mail_folder_mapping: mailMapping } : {}),
          conflict_strategy: form.strategy,
          threads: form.threads,
          bandwidth_mbps: form.bandwidthMbps,
        },
      });
      if (result.ok === false) { onError(translateApiError(result.errorCode)); return; }
      if (!result.data?.id) throw new Error();
      const previewResult = await getRestorePreview<RestorePreview>({ previewId: result.data.id });
      if (previewResult.ok !== false && previewResult.data) setPreview(previewResult.data);
      updateForm({ directPassword: '', directRefreshToken: '' });
    } catch { onError(t('backup.restoreFailed')); } finally { setPreviewLoading(false); }
  };

  const cancelPreview = async () => {
    if (!preview) return;
    await cancelRestorePreview({ previewId: preview.id });
    setPreview(null);
    clearPassphrase();
  };

  const canStart = !starting && preview?.status === 'READY' && (!encrypted || Boolean(passphrase));

  /** Returns whether the restore was started. */
  const start = async (): Promise<boolean> => {
    if (!preview || !canStart) return false;
    onError('');
    try {
      const result = await send(
        () => consumeRestorePreview({ previewId: preview.id, passphrase: encrypted ? passphrase : undefined }),
        (failure) => translateApiError(failure.errorCode),
      );
      if (!result) return false;
      if (!result.data?.restore_run_id) throw new Error();
      const started: RestoreRun = {
        id: result.data.restore_run_id,
        status: 'QUEUED',
        total_files: preview.total_files,
        processed_files: 0,
        total_bytes: preview.total_bytes,
        processed_bytes: 0,
        failed_files: 0,
      };
      setRun(started);
      setHistory((runs) => [started, ...runs]);
      setPreview(null);
      clearPassphrase();
      return true;
    } catch {
      onError(t('backup.restoreFailed'));
      return false;
    }
  };

  const cancelRun = async () => {
    if (run) await cancelRestoreRun({ runId: run.id });
  };

  const cancelHistoryRun = async (id: string) => {
    const result = await cancelRestoreRun({ runId: id });
    if (result.ok === false) { onError(translateApiError(result.errorCode)); return; }
    setHistory((runs) => runs.map((entry) => entry.id === id ? { ...entry, status: 'CANCELLING' } : entry));
  };

  const loadItems = async (id: string) => {
    setItemsRunID(id);
    const result = await listRestoreRunItems<RestoreItem>({ runId: id });
    if (result.ok === false) { onError(translateApiError(result.errorCode)); return; }
    setItems(result.data || []);
  };

  const downloadReport = async (id: string) => {
    try {
      const response = await downloadRestoreReport({ runId: id });
      const responseError = await apiResponseError(response);
      if (responseError) { onError(translateApiError(responseError.errorCode)); return; }
      const blobURL = URL.createObjectURL(await response.blob());
      const link = document.createElement('a');
      link.href = blobURL;
      link.download = 'restore-report.csv';
      link.click();
      window.setTimeout(() => URL.revokeObjectURL(blobURL), 0);
    } catch { onError(t('backup.restoreFailed')); }
  };

  return {
    open, changeOpen, profiles, form, updateForm, targetReady,
    mailSourceFolders, mailTargetFolders, mailMapping, mailFoldersLoading, mailFoldersError,
    loadMailFolders, updateMailMapping,
    preview, previewLoading, createPreview, cancelPreview,
    passphraseField, canStart, starting, startError, start,
    run, cancelRun,
    history, cancelHistoryRun, downloadReport, items, itemsRunID, loadItems,
  };
}
