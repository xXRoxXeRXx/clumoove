import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';
import { EmptyState } from '@astryxdesign/core/EmptyState';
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
import { Button } from '../Button';
import { BackupEncryptionBadge } from '../BackupEncryptionBadge';
import { BackupSnapshotBrowser } from '../BackupSnapshotBrowser';
import { ImportBackupDialog } from '../ImportBackupDialog';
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
  const { formatBytes, formatDateTime } = useFormat();
  const translateApiError = useApiError();
  const toast = useToast();
  const confirm = useConfirm();
  const [controlLoading, setControlLoading] = useState<string | null>(null);
  const [importing, setImporting] = useState(false);
  const [browseJob, setBrowseJob] = useState<BackupJob | null>(null);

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
    const accepted = await confirm({
      title: t(job.imported ? 'backup.removeImportTitle' : 'backup.deleteTitle'),
      message: t(job.imported ? 'backup.removeImportConfirm' : 'backup.deleteConfirm'),
      confirmLabel: t(job.imported ? 'backup.removeImport' : 'backup.deleteRepository'),
    });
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

  if (browseJob) return <BackupSnapshotBrowser jobID={browseJob.id} encrypted={browseJob.encrypted === true} onBack={() => setBrowseJob(null)} />;
  if (loading) return <div className="py-20 text-center text-xs text-[var(--color-text-muted)]">{t('common.loading')}</div>;
  if (error) {
    return (
      <div role="alert">
        <Banner status="error" title={error} />
      </div>
    );
  }

  const importControls = (
    <>
      <div className="mb-4 flex justify-end">
        <Button variant="secondary" size="sm" onClick={() => setImporting(true)}>
          <CloudArrowDownIcon className="size-4" aria-hidden="true" />
          <span>{t('backup.import')}</span>
        </Button>
      </div>
      {importing && (
        <ImportBackupDialog
          onClose={() => setImporting(false)}
          onImported={(id) => {
            setImporting(false);
            onSelectActiveBackup?.(id);
          }}
        />
      )}
    </>
  );
  if (backupJobs.length === 0) {
    return (
      <>
        {importControls}
        <div className="py-12">
          <EmptyState
            title={t('backup.none')}
            description={t('backup.noneHint')}
          />
        </div>
      </>
    );
  }

  return (
    <div className="overflow-x-auto">
      {importControls}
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
                        setBrowseJob(job);
                      }
                    }}
                    className="flex flex-col text-left group hover:opacity-80 transition-opacity"
                    title={t('backup.openDetail')}
                  >
                    <div className="flex items-center gap-2 text-xs font-semibold text-[var(--color-text-primary)]">
                      <span className="capitalize">{job.source_provider || '…'}</span>
                      <span aria-hidden="true">→</span>
                      <span className="capitalize">{job.target_provider}</span>
                    </div>
                    <p className="mt-1 max-w-48 truncate text-[10px] text-[var(--color-text-muted)]" title={job.selected_paths.join(', ')}>
                      {job.selected_paths.join(', ')}
                    </p>
                  </button>
                  <div className="mt-2"><BackupEncryptionBadge encrypted={job.encrypted} /></div>
                </td>
                <td data-label={t('migrations.status')} className="px-4 py-4">
                  <StatusBadge status={badgeStatus} size="sm" />
                  {job.status === 'WAITING_RATE_LIMIT' && job.resume_after && (
                    <p className="mt-1 text-[10px] text-[var(--color-text-muted)]">
                      {t('migrations.nextAttempt', { time: formatDateTime(job.resume_after) })}
                    </p>
                  )}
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
                  <div className="font-medium text-[var(--color-text-primary)]">{job.imported ? t('backup.importedSchedule') : formatCronHuman(job.cron_expression, t)}</div>
                </td>
                <td data-label={t('migrations.actions')} className="px-4 py-4 text-right whitespace-nowrap">
                  <div className="flex justify-end items-center gap-2">
                    {!job.imported && (
                      <>
                        <Button
                          variant="icon"
                          size="sm"
                          onClick={() => void handleAction(job, 'run')}
                          disabled={!canPerform(job, 'start') || controlLoading !== null}
                          ariaLabel={t('backup.run')}
                        >
                          <ArrowPathIcon className={`size-4${controlLoading === `${job.id}:run` ? ' animate-spin' : ''}`} aria-hidden="true" />
                        </Button>
                        <PauseResumeIconButton
                          toggleAction={toggleAction}
                          loading={Boolean(controlLoading?.startsWith(`${job.id}:pause`) || controlLoading?.startsWith(`${job.id}:resume`))}
                          disabled={controlLoading !== null}
                          pauseLabel={t('backup.pause')}
                          resumeLabel={t('backup.resume')}
                          onClick={() => { if (toggleAction) void handleAction(job, toggleAction); }}
                        />
                      </>
                    )}
                    <Button
                      variant="icon"
                      size="sm"
                      onClick={() => void handleDelete(job)}
                      disabled={controlLoading !== null || job.status === 'DELETING'}
                      className="text-[var(--color-error-text)] hover:bg-[var(--color-error-bg)]"
                      ariaLabel={t(job.imported ? 'backup.removeImport' : 'backup.deleteRepository')}
                    >
                      {controlLoading === `${job.id}:delete` ? (
                        <ArrowPathIcon className="size-4 animate-spin" aria-hidden="true" />
                      ) : (
                        <TrashIcon className="size-4" aria-hidden="true" />
                      )}
                    </Button>
                    {job.source_profile_id && onOpenFileManager && (
                      <Button
                        variant="icon"
                        size="sm"
                        onClick={(event) => {
                          event.stopPropagation();
                          onOpenFileManager(job.source_profile_id!, commonParentPath(job.selected_paths));
                        }}
                        ariaLabel={t('files.openSource')}
                      >
                        <CloudArrowDownIcon className="size-4" aria-hidden="true" />
                      </Button>
                    )}
                    {job.target_profile_id && onOpenFileManager && (
                      <Button
                        variant="icon"
                        size="sm"
                        onClick={(event) => {
                          event.stopPropagation();
                          onOpenFileManager(job.target_profile_id!, job.target_dir || '/');
                        }}
                        ariaLabel={t('files.openTarget')}
                      >
                        <CloudArrowUpIcon className="size-4" aria-hidden="true" />
                      </Button>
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
