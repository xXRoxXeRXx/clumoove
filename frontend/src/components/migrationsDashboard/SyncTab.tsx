import { useState, useCallback } from 'react';
import type React from 'react';
import { useTranslation } from 'react-i18next';
import type { SyncJob } from '../../types';
import { useFormat } from '../../utils/format';
import { useApiError } from '../../utils/apiError';
import { useConfirm } from '../../contexts/useConfirm';
import { useToast } from '../../contexts/useToast';
import { apiErrorMessage } from '../../utils/apiClient';
import { deleteSync, pauseSync, resumeSync } from '../../api/sync';
import { pauseResumeAction } from '../../utils/jobActions';
import { StatusBadge } from '../StatusBadge';
import { ProgressBar } from '../ProgressBar';
import {
  ArrowPathIcon,
  CalendarDaysIcon,
  CloudArrowDownIcon,
  CloudArrowUpIcon,
  TrashIcon,
} from '../icons';
import { commonParentPath } from './paths';
import { PauseResumeIconButton } from './shared';

export interface SyncTabProps {
  syncJobs: SyncJob[];
  searchTerm?: string;
  statusFilter?: string;
  loading: boolean;
  error: string;
  removeSyncJob: (id: string) => void;
  removeSyncJobs: (ids: Iterable<string>) => void;
  setSyncJobStatus: (id: string, status: SyncJob['status']) => void;
  onSelectActiveSync?: (id: string) => void;
  onStartNewSync: () => void;
  onOpenFileManager?: (profileId: string, path: string) => void;
}

const isDeletableSync = (status: string) =>
  !['RUNNING', 'INDEXING', 'VERIFYING'].includes(status);

export function SyncTab({
  syncJobs,
  searchTerm = '',
  statusFilter = 'all',
  loading,
  error,
  removeSyncJob,
  removeSyncJobs,
  setSyncJobStatus,
  onSelectActiveSync,
  onStartNewSync,
  onOpenFileManager,
}: SyncTabProps) {
  const [deleteLoading, setDeleteLoading] = useState<string | null>(null);
  const [deleteAllLoading, setDeleteAllLoading] = useState<boolean>(false);
  const [controlLoading, setControlLoading] = useState<string | null>(null);

  const { t } = useTranslation();
  const { formatBytes, formatDateTime } = useFormat();
  const translateApiError = useApiError();
  const confirm = useConfirm();
  const toast = useToast();

  const handleDelete = async (id: string, e: React.MouseEvent) => {
    e.stopPropagation();
    const ok = await confirm({ message: t('sync.deleteConfirm') });
    if (!ok) return;

    setDeleteLoading(id);
    try {
      const result = await deleteSync({ syncId: id });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('sync.deleteFailed')));
      removeSyncJob(id);
    } catch (err: unknown) {
      toast(err instanceof Error ? err.message : t('sync.deleteFailed'), 'error');
    } finally {
      setDeleteLoading(null);
    }
  };

  const matchesSyncFilter = useCallback((job: SyncJob) => {
    const matchSearch = !searchTerm || [job.id, job.source_provider, job.target_provider, job.source_url, job.target_url]
      .some((val) => val && String(val).toLowerCase().includes(searchTerm.toLowerCase()));
    if (!matchSearch) return false;

    if (statusFilter === 'active') return job.status === 'RUNNING' || job.status === 'INDEXING' || job.status === 'VERIFYING';
    if (statusFilter === 'completed') return job.status === 'COMPLETED' || (job.status === 'IDLE' && job.last_run_status !== 'FAILED');
    if (statusFilter === 'failed') return job.status === 'FAILED' || (job.status === 'IDLE' && job.last_run_status === 'FAILED');
    if (statusFilter === 'paused') return job.status === 'PAUSED' || job.status === 'PAUSED_CONNECTION_LOSS';
    return true;
  }, [searchTerm, statusFilter]);

  const filteredSyncJobs = syncJobs.filter(matchesSyncFilter);
  const deletableSyncJobs = filteredSyncJobs.filter((j) => isDeletableSync(j.status));

  const handleDeleteAllSyncs = async () => {
    const ids = deletableSyncJobs.map((j) => j.id);
    if (ids.length === 0) return;

    const ok = await confirm({
      message: t('sync.deleteAllConfirm', { count: ids.length }),
      confirmLabel: t('sync.deleteAll'),
    });
    if (!ok) return;

    setDeleteAllLoading(true);
    let failCount = 0;
    let firstErrorCode: string | null = null;
    const successIds = new Set<string>();

    for (const id of ids) {
      try {
        const result = await deleteSync({ syncId: id });
        if (result.ok === true) {
          successIds.add(id);
        } else {
          failCount++;
          if (
            !firstErrorCode
            && !result.networkError
            && result.errorCode
            && result.errorCode !== 'UNKNOWN'
          ) {
            firstErrorCode = result.errorCode;
          }
        }
      } catch {
        failCount++;
      }
    }

    if (successIds.size > 0) {
      removeSyncJobs(successIds);
    }

    if (failCount > 0) {
      toast(firstErrorCode ? translateApiError(firstErrorCode) : t('sync.deleteFailed'), 'error');
    }

    setDeleteAllLoading(false);
  };

  const handleSyncControl = async (job: SyncJob, e: React.MouseEvent) => {
    e.stopPropagation();
    const action = pauseResumeAction(job);
    if (!action) return;
    setControlLoading(job.id);
    try {
      const result = action === 'pause'
        ? await pauseSync({ syncId: job.id })
        : await resumeSync({ syncId: job.id });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('dashboard.actionFailedMsg', { action })));
      if (action === 'pause') {
        setSyncJobStatus(job.id, 'PAUSED');
      }
    } catch (err) {
      toast(err instanceof Error ? err.message : t('dashboard.actionFailedMsg', { action }), 'error');
    } finally {
      setControlLoading(null);
    }
  };

  if (loading) {
    return (
      <div className="flex flex-col items-center justify-center py-20 gap-4">
        <p className="text-xs font-mono text-[var(--color-text-muted)]">{t('common.loading')}</p>
      </div>
    );
  }

  if (error) {
    return (
      <div className="ui-card p-4 bg-[var(--color-error-bg)] border-[var(--color-error-border)] text-[var(--color-error-text)] text-xs font-mono text-center">
        {error}
      </div>
    );
  }

  if (filteredSyncJobs.length === 0) {
    return (
      <div className="ui-card text-center py-16 border-2 border-dashed bg-[var(--color-bg-tertiary)]">
        <p className="font-display font-bold text-[var(--color-text-secondary)]">{t('sync.noSyncJobs')}</p>
        <p className="text-[10px] text-[var(--color-text-muted)] font-mono mt-1 mb-5">{t('sync.noSyncSub')}</p>
        <button
          onClick={onStartNewSync}
          className="ui-button-primary px-5 py-2.5 text-xs font-bold font-mono uppercase tracking-wider"
        >
          {t('sync.startFirst')}
        </button>
      </div>
    );
  }

  return (
    <div className="overflow-x-auto">
      <table className="w-full text-left border-collapse min-w-[600px]">
        <thead>
          <tr className="border-b border-[var(--color-border)]/60 text-[10px] font-bold text-[var(--color-text-muted)] uppercase font-mono tracking-wider">
            <th className="py-4.5 px-4 font-semibold">{t('migrations.createdAt')}</th>
            <th className="py-4.5 px-4 font-semibold">{t('migrations.sourceTarget')}</th>
            <th className="py-4.5 px-4 font-semibold">{t('migrations.status')}</th>
            <th className="py-4.5 px-4 font-semibold">{t('migrations.progress')}</th>
            <th className="py-4.5 px-4 font-semibold text-right">{t('migrations.actions')}</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-[var(--color-border-light)]">
          {filteredSyncJobs.map((job) => (
            <tr key={job.id} className="transition-colors hover:bg-[var(--color-bg-tertiary)]">
              <td className="py-4 px-4 whitespace-nowrap">
                <div className="flex items-center gap-2 text-xs font-mono text-[var(--color-text-secondary)]">
                  <CalendarDaysIcon className="size-4 text-[var(--color-text-muted)]" aria-hidden="true" />
                  {formatDateTime(job.created_at)}
                </div>
              </td>
              <td className="py-4 px-4">
                <button type="button" onClick={() => onSelectActiveSync?.(job.id)} className="flex w-full items-center gap-2.5 text-left" aria-label={t('migrations.sourceTarget')}>
                  <div className="flex flex-col text-left min-w-0">
                    <span className="text-xs font-bold text-[var(--color-text-primary)] capitalize">
                      {job.source_provider}
                    </span>
                    <span className="text-[10px] text-[var(--color-text-muted)] max-w-[130px] truncate block">
                      {job.source_url || t('migrations.oauth')}
                    </span>
                    <span className="text-[10px] font-mono text-[var(--color-text-secondary)] max-w-[130px] truncate block" title={job.selected_paths?.join(', ') || '/'}>
                      {t('sync.sourcePath')}: {job.selected_paths && job.selected_paths.length > 0 ? job.selected_paths.join(', ') : '/'}
                    </span>
                  </div>
                  <span className="text-[var(--color-text-muted)]" aria-hidden="true">→</span>
                  <div className="flex flex-col text-left min-w-0">
                    <span className="text-xs font-bold text-[var(--color-text-primary)] capitalize">
                      {job.target_provider}
                    </span>
                    <span className="text-[10px] text-[var(--color-text-muted)] max-w-[130px] truncate block">
                      {job.target_url || t('migrations.oauth')}
                    </span>
                    <span className="text-[10px] font-mono text-[var(--color-text-secondary)] max-w-[130px] truncate block" title={job.target_dir || '/'}>
                      {t('sync.targetPath')}: {job.target_dir || '/'}
                    </span>
                  </div>
                </button>
              </td>
              <td className="py-4 px-4 whitespace-nowrap">
                <StatusBadge status={job.status} size="sm" />
              </td>
              <td className="py-4 px-4 min-w-[140px]">
                {(() => {
                  const isVerifying = job.status === 'VERIFYING';
                  const totalBytes = job.total_bytes ?? 0;
                  const processedBytes = job.processed_bytes ?? 0;
                  const liveBytes = job.live_bytes ?? processedBytes;
                  const displayedBytes = totalBytes > 0
                    ? Math.min(totalBytes, Math.max(processedBytes, liveBytes))
                    : processedBytes;
                  const progress = isVerifying
                    ? (job.total_files > 0 ? Math.min(100, Math.round(((job.verified_files || 0) / job.total_files) * 100)) : 0)
                    : totalBytes > 0
                      ? Math.min(100, Math.round((displayedBytes / totalBytes) * 100))
                      : job.total_files > 0
                        ? Math.min(100, Math.round((job.processed_files / job.total_files) * 100))
                        : 0;
                  const valueText = isVerifying
                    ? t('migrations.verifyingCount', { verified: job.verified_files || 0, total: job.total_files })
                    : t('migrations.filesCount', { processed: job.processed_files, total: job.total_files });
                  const color = job.status === 'FAILED' ? 'bg-[var(--color-error-text)]' : job.status === 'COMPLETED_WITH_ERRORS' ? 'bg-[var(--color-warning-border)]' : progress === 100 ? 'bg-[var(--color-success-text)]' : 'bg-[var(--color-bg-inverse)]';
                  return (
                    <div className="flex flex-col gap-1.5">
                      <div className="flex items-center justify-between text-[10px] font-mono text-[var(--color-text-muted)]">
                        <span>{valueText}</span>
                        {!isVerifying && totalBytes > 0 && <span>{formatBytes(displayedBytes)}</span>}
                      </div>
                      <ProgressBar label={t('migrations.progress')} value={progress} valueText={valueText} className="h-1.5" indicatorClassName={color} />
                    </div>
                  );
                })()}
              </td>
              <td className="py-4 px-4 text-right whitespace-nowrap">
                <div className="flex justify-end items-center gap-2">
                  <PauseResumeIconButton
                    toggleAction={pauseResumeAction(job)}
                    loading={controlLoading === job.id}
                    disabled={controlLoading === job.id}
                    pauseLabel={t('sync.pause')}
                    resumeLabel={t('sync.resume')}
                    onClick={(e) => handleSyncControl(job, e)}
                  />
                  <button
                    onClick={(e) => handleDelete(job.id, e)}
                    disabled={deleteLoading === job.id}
                    className="ui-button-secondary p-2 text-[var(--color-error-text)] hover:bg-[var(--color-error-bg)] disabled:opacity-30"
                    aria-label={t('sync.deleteJob')}
                    title={t('sync.deleteJob')}
                  >
                    {deleteLoading === job.id
                      ? <ArrowPathIcon className="size-4 animate-spin" aria-hidden="true" />
                      : <TrashIcon className="size-4" aria-hidden="true" />}
                  </button>
                  {job.source_profile_id && onOpenFileManager && (
                    <button
                      type="button"
                      onClick={(event) => { event.stopPropagation(); onOpenFileManager(job.source_profile_id!, commonParentPath(job.selected_paths)); }}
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
                      onClick={(event) => { event.stopPropagation(); onOpenFileManager(job.target_profile_id!, job.target_dir || '/'); }}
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
          ))}
        </tbody>
      </table>
      {deletableSyncJobs.length > 3 && (
        <div className="p-4 flex justify-end">
          <button
            onClick={handleDeleteAllSyncs}
            disabled={deleteAllLoading}
            className="ui-button-secondary text-[var(--color-error-text)] hover:bg-[var(--color-error-bg)] flex items-center gap-2 px-3 py-1.5 text-xs font-medium disabled:opacity-30"
            aria-label={t('sync.deleteAll')}
            title={t('sync.deleteAll')}
          >
            {deleteAllLoading ? (
              <ArrowPathIcon className="size-4 animate-spin" aria-hidden="true" />
            ) : (
              <TrashIcon className="size-4" aria-hidden="true" />
            )}
            <span>{t('sync.deleteAll')}</span>
          </button>
        </div>
      )}
    </div>
  );
}
