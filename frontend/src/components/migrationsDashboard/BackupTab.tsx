import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import type { BackupJob } from '../../types';
import { useFormat } from '../../utils/format';
import { useApiError } from '../../utils/apiError';
import { useConfirm } from '../../contexts/useConfirm';
import { useToast } from '../../contexts/useToast';
import { apiErrorMessage } from '../../utils/apiClient';
import { controlBackup, deleteBackup } from '../../api/backups';
import { formatCronHuman } from '../../utils/cronFormatter';
import { backupBadgeStatus } from '../../utils/backupPresentation';
import { canPerform, pauseResumeAction } from '../../utils/jobActions';
import { StatusBadge } from '../StatusBadge';
import { BackupSnapshotBrowser } from '../BackupSnapshotBrowser';
import {
  ArrowPathIcon,
  CloudArrowDownIcon,
  CloudArrowUpIcon,
  TrashIcon,
} from '../icons';
import { commonParentPath } from './paths';
import { PauseResumeIconButton } from './shared';

export interface BackupTabProps {
  backupJobs: BackupJob[];
  loading: boolean;
  error: string;
  setBackupJobStatus: (id: string, status: BackupJob['status']) => void;
  onSelectActiveBackup?: (id: string) => void;
  onOpenFileManager?: (profileId: string, path: string) => void;
}

export function BackupTab({
  backupJobs,
  loading,
  error,
  setBackupJobStatus,
  onSelectActiveBackup,
  onOpenFileManager,
}: BackupTabProps) {
  const { t } = useTranslation();
  const { formatBytes } = useFormat();
  const translateApiError = useApiError();
  const toast = useToast();
  const confirm = useConfirm();
  const [controlLoading, setControlLoading] = useState<string | null>(null);
  const [browseJobID, setBrowseJobID] = useState<string | null>(null);

  const handleAction = async (job: BackupJob, action: 'run' | 'pause' | 'resume') => {
    setControlLoading(`${job.id}:${action}`);
    try {
      const result = await controlBackup({ backupId: job.id, action });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('backup.actionFailed')));
      setBackupJobStatus(job.id, action === 'pause' ? 'PAUSED' : action === 'resume' ? 'IDLE' : 'QUEUED');
    } catch (err: unknown) {
      toast(err instanceof Error ? err.message : t('backup.actionFailed'), 'error');
    } finally {
      setControlLoading(null);
    }
  };

  const handleDelete = async (job: BackupJob) => {
    const accepted = await confirm({ title: t('backup.deleteTitle'), message: t('backup.deleteConfirm'), confirmLabel: t('backup.deleteRepository') });
    if (!accepted) return;
    setControlLoading(`${job.id}:delete`);
    try {
      const result = await deleteBackup({ backupId: job.id });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('backup.actionFailed')));
      setBackupJobStatus(job.id, 'DELETING');
    } catch (err: unknown) {
      toast(err instanceof Error ? err.message : t('backup.actionFailed'), 'error');
    } finally {
      setControlLoading(null);
    }
  };

  if (browseJobID) return <BackupSnapshotBrowser jobID={browseJobID} onBack={() => setBrowseJobID(null)} />;
  if (loading) return <div className="py-20 text-center text-xs text-[var(--color-text-muted)]">{t('common.loading')}</div>;
  if (error) return <div className="ui-alert ui-alert-error p-4 text-sm" role="alert">{error}</div>;
  if (backupJobs.length === 0) {
    return (
      <div className="ui-card border-2 border-dashed bg-[var(--color-bg-tertiary)] py-16 text-center">
        <p className="font-display font-bold text-[var(--color-text-secondary)]">{t('backup.none')}</p>
        <p className="mt-1 text-xs text-[var(--color-text-muted)]">{t('backup.noneHint')}</p>
      </div>
    );
  }

  return (
    <div className="overflow-x-auto">
      <table className="ui-responsive-table w-full border-collapse text-left">
        <thead>
          <tr className="border-b border-[var(--color-border)]/60 text-[10px] font-bold uppercase tracking-wider text-[var(--color-text-muted)]">
            <th className="px-4 py-4 font-semibold">{t('migrations.sourceTarget')}</th>
            <th className="px-4 py-4 font-semibold">{t('migrations.status')}</th>
            <th className="px-4 py-4 font-semibold">{t('backup.metrics')}</th>
            <th className="px-4 py-4 font-semibold">{t('backup.nextSchedule')}</th>
            <th className="px-4 py-4 text-right font-semibold">{t('migrations.actions')}</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-[var(--color-border-light)]">
          {backupJobs.map((job) => {
            const toggleAction = pauseResumeAction(job);
            const badgeStatus = backupBadgeStatus(job.status);
            return (
              <tr key={job.id} className="hover:bg-[var(--color-bg-tertiary)]">
                <td data-label={t('migrations.sourceTarget')} className="px-4 py-4">
                  <button
                    type="button"
                    onClick={() => {
                      if (onSelectActiveBackup) {
                        onSelectActiveBackup(job.id);
                      } else {
                        setBrowseJobID(job.id);
                      }
                    }}
                    className="flex flex-col text-left group hover:opacity-80 transition-opacity"
                    title={t('backup.openDetail')}
                  >
                    <div className="flex items-center gap-2 text-xs font-semibold text-[var(--color-text-primary)]">
                      <span className="capitalize">{job.source_provider}</span>
                      <span aria-hidden="true">→</span>
                      <span className="capitalize">{job.target_provider}</span>
                    </div>
                    <p className="mt-1 max-w-48 truncate text-[10px] font-mono text-[var(--color-text-muted)]" title={job.selected_paths.join(', ')}>
                      {job.selected_paths.join(', ')}
                    </p>
                  </button>
                </td>
                <td data-label={t('migrations.status')} className="px-4 py-4">
                  <StatusBadge status={badgeStatus} size="sm" />
                  {typeof job.error_code === 'string' && job.error_code.trim() !== '' && (
                    <p className="mt-2 max-w-64 text-xs text-[var(--color-error-text)]" role="alert">
                      {translateApiError(job.error_code)}
                    </p>
                  )}
                </td>
                <td data-label={t('backup.metrics')} className="px-4 py-4 text-xs text-[var(--color-text-secondary)]">
                  <div>{t('migrations.filesCount', { processed: job.processed_files, total: job.total_files })}</div>
                  <div className="mt-1 text-[10px] text-[var(--color-text-muted)]">{formatBytes(job.processed_bytes)} · {t('backup.deduplicated', { value: formatBytes(job.deduplicated_bytes) })}</div>
                </td>
                <td data-label={t('backup.nextSchedule')} className="px-4 py-4 text-xs text-[var(--color-text-secondary)]">
                  <div className="font-medium text-[var(--color-text-primary)]">{formatCronHuman(job.cron_expression, t)}</div>
                </td>
                <td data-label={t('migrations.actions')} className="px-4 py-4 text-right whitespace-nowrap">
                  <div className="flex justify-end items-center gap-2">
                    <button
                      type="button"
                      onClick={() => void handleAction(job, 'run')}
                      disabled={!canPerform(job, 'start') || controlLoading !== null}
                      className="ui-button-secondary p-2 hover:bg-[var(--color-bg-tertiary)] disabled:opacity-30"
                      aria-label={t('backup.run')}
                      title={t('backup.run')}
                    >
                      <ArrowPathIcon className={`size-4${controlLoading === `${job.id}:run` ? ' animate-spin' : ''}`} aria-hidden="true" />
                    </button>
                    <PauseResumeIconButton
                      toggleAction={toggleAction}
                      loading={Boolean(controlLoading?.startsWith(`${job.id}:pause`) || controlLoading?.startsWith(`${job.id}:resume`))}
                      disabled={controlLoading !== null}
                      pauseLabel={t('backup.pause')}
                      resumeLabel={t('backup.resume')}
                      onClick={() => { if (toggleAction) void handleAction(job, toggleAction); }}
                    />
                    <button
                      type="button"
                      onClick={() => void handleDelete(job)}
                      disabled={controlLoading !== null || job.status === 'DELETING'}
                      className="ui-button-secondary p-2 text-[var(--color-error-text)] hover:bg-[var(--color-error-bg)] disabled:opacity-30"
                      aria-label={t('backup.deleteRepository')}
                      title={t('backup.deleteRepository')}
                    >
                      {controlLoading === `${job.id}:delete` ? (
                        <ArrowPathIcon className="size-4 animate-spin" aria-hidden="true" />
                      ) : (
                        <TrashIcon className="size-4" aria-hidden="true" />
                      )}
                    </button>
                    {job.source_profile_id && onOpenFileManager && (
                      <button
                        type="button"
                        onClick={(event) => {
                          event.stopPropagation();
                          onOpenFileManager(job.source_profile_id!, commonParentPath(job.selected_paths));
                        }}
                        className="ui-button-secondary p-2 hover:bg-[var(--color-bg-tertiary)]"
                        aria-label={t('files.openSource')}
                        title={t('files.openSource')}
                      >
                        <CloudArrowDownIcon className="size-4" aria-hidden="true" />
                      </button>
                    )}
                    {job.target_profile_id && onOpenFileManager && (
                      <button
                        type="button"
                        onClick={(event) => {
                          event.stopPropagation();
                          onOpenFileManager(job.target_profile_id!, job.target_dir || '/');
                        }}
                        className="ui-button-secondary p-2 hover:bg-[var(--color-bg-tertiary)]"
                        aria-label={t('files.openTarget')}
                        title={t('files.openTarget')}
                      >
                        <CloudArrowUpIcon className="size-4" aria-hidden="true" />
                      </button>
                    )}
                  </div>
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
