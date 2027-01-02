import { useState, useEffect, useCallback } from 'react';
import { Banner } from '@astryxdesign/core/Banner';
import { Card } from '@astryxdesign/core/Card';
import { EmptyState } from '@astryxdesign/core/EmptyState';
import { isMailProvider, type BackupJob, type BackupRun } from '../types';
import { useTranslation } from 'react-i18next';
import { useFormat, formatDuration } from '../utils/format';
import { useApiError } from '../utils/apiError';
import { useToast } from '../contexts/useToast';
import { useConfirm } from '../contexts/useConfirm';
import { useTransferMetrics } from '../hooks/useTransferMetrics';
import {
  decodeJobListDetailFrame,
  useLiveTransferDetail,
  type LiveTransferDetailAdapter,
} from '../hooks/useLiveTransferDetail';
import { Button } from './Button';
import { StatusBadge } from './StatusBadge';
import { apiErrorMessage } from '../utils/apiClient';
import { backupStreamUrl, controlBackup, deleteBackup, getBackup, listBackupRuns } from '../api/backups';
import { logger } from '../utils/logger';
import { TransferDetailHeader } from './TransferDetailHeader';
import { TransferProgress } from './TransferProgress';
import { TransferEndpoints } from './TransferEndpoints';
import { LoadingIndicator } from './LoadingIndicator';
import { Tabs, type TabItem } from './Tabs';
import { BackupEncryptionBadge } from './BackupEncryptionBadge';
import { EditBackupModal } from './EditBackupModal';
import { BackupSnapshotBrowser } from './BackupSnapshotBrowser';
import { ReplaceCredentialsDialog } from './ReplaceCredentialsDialog';
import { ChangePassphraseDialog, TestPassphraseDialog } from './BackupPassphraseDialogs';
import { formatCronHuman } from '../utils/cronFormatter';
import { backupBadgeStatus, isActiveBackupStatus } from '../utils/backupPresentation';
import { canPerform, pauseResumeAction } from '../utils/jobActions';
import {
  ArrowPathIcon,
  CalendarDaysIcon,
  CircleStackIcon,
  KeyIcon,
  LockClosedIcon,
  PauseIcon,
  PencilIcon,
  PlayIcon,
  TrashIcon,
} from './icons';

interface BackupDashboardProps {
  backupId: string;
  onBack: () => void;
}

type BackupDashboardTab = 'overview' | 'runs' | 'snapshots';

const backupDetailAdapter: LiveTransferDetailAdapter<BackupJob> = {
  fetchSnapshot: (backupId, signal) => getBackup<BackupJob>({ backupId, signal }),
  streamUrl: () => backupStreamUrl(),
  eventName: 'backup_jobs',
  decodeFrame: decodeJobListDetailFrame,
  loadFailureKey: 'backup.loadFailed',
};

export function BackupDashboard({ backupId, onBack }: BackupDashboardProps) {
  const { t } = useTranslation();
  const { formatBytes, formatDateTime, formatPercent } = useFormat();
  const translateApiError = useApiError();
  const toast = useToast();
  const confirm = useConfirm();

  const [runs, setRuns] = useState<BackupRun[]>([]);
  const [runsLoading, setRunsLoading] = useState<boolean>(false);
  const [actionLoading, setActionLoading] = useState<string | null>(null);
  const [isEditing, setIsEditing] = useState<boolean>(false);
  const [isReplacingCredentials, setIsReplacingCredentials] = useState<boolean>(false);
  const [passphraseDialog, setPassphraseDialog] = useState<'test' | 'change' | null>(null);
  const [activeTab, setActiveTab] = useState<BackupDashboardTab>('overview');

  const { speed, eta, updateMetrics } = useTransferMetrics();

  const {
    item: job,
    loading,
    error,
    setItem: setJob,
  } = useLiveTransferDetail({
    id: backupId,
    adapter: backupDetailAdapter,
    onItem: (item) => {
      updateMetrics({
        processed_bytes: item.processed_bytes,
        total_bytes: item.total_bytes,
        status: item.status,
      });
    },
  });

  const fetchRuns = useCallback(async () => {
    setRunsLoading(true);
    try {
      const result = await listBackupRuns<BackupRun>({ backupId });
      if (result.ok === false) {
        throw new Error(apiErrorMessage(result, translateApiError, t('backup.loadFailed')));
      }
      setRuns(result.data || []);
    } catch (err: unknown) {
      logger.error('Failed to load backup runs', err);
    } finally {
      setRunsLoading(false);
    }
  }, [backupId, t, translateApiError]);

  useEffect(() => {
    let cancelled = false;
    async function loadInitialRuns(): Promise<void> {
      try {
        const result = await listBackupRuns<BackupRun>({ backupId });
        if (!cancelled && result.ok !== false) {
          setRuns(result.data || []);
        }
      } catch (err: unknown) {
        logger.error('Failed to load initial backup runs', err);
      }
    }
    void loadInitialRuns();
    return () => {
      cancelled = true;
    };
  }, [backupId]);

  const handleAction = async (action: 'run' | 'pause' | 'resume') => {
    setActionLoading(action);
    try {
      const result = await controlBackup({ backupId, action });
      if (result.ok === false) {
        throw new Error(apiErrorMessage(result, translateApiError, t('backup.actionFailed')));
      }
      setJob((current) => current ? {
        ...current,
        status: action === 'pause' ? 'PAUSED' : action === 'resume' ? 'IDLE' : 'QUEUED',
      } : current);
      void fetchRuns();
    } catch (err: unknown) {
      toast(err instanceof Error ? err.message : t('backup.actionFailed'), 'error');
    } finally {
      setActionLoading(null);
    }
  };

  const handleDelete = async () => {
    const accepted = await confirm({
      title: t(job?.imported ? 'backup.removeImportTitle' : 'backup.deleteTitle'),
      message: t(job?.imported ? 'backup.removeImportConfirm' : 'backup.deleteConfirm'),
      confirmLabel: t(job?.imported ? 'backup.removeImport' : 'backup.deleteRepository'),
    });
    if (!accepted) return;

    setActionLoading('delete');
    try {
      const result = await deleteBackup({ backupId });
      if (result.ok === false) {
        throw new Error(apiErrorMessage(result, translateApiError, t('backup.actionFailed')));
      }
      toast(t(job?.imported ? 'backup.removeImport' : 'backup.deleteRepository'), 'success');
      onBack();
    } catch (err: unknown) {
      toast(err instanceof Error ? err.message : t('backup.actionFailed'), 'error');
      setActionLoading(null);
    }
  };

  if (loading) {
    return (
      <div className="flex min-h-[50vh] items-center justify-center p-8">
        <LoadingIndicator label={t('common.loading')} />
      </div>
    );
  }

  if (error || !job) {
    return (
      <div className="space-y-4 p-6 text-center">
        <div role="alert">
          <Banner status="error" title={error || t('backup.loadFailed')} />
        </div>
        <Button variant="secondary" onClick={onBack}>
          {t('common.back')}
        </Button>
      </div>
    );
  }

  const isRunning = isActiveBackupStatus(job.status); // presentation only
  const canRun = canPerform(job, 'start');
  const toggleAction = pauseResumeAction(job);
  const badgeStatus = backupBadgeStatus(job.status);

  const totalBytes = job.total_bytes || 0;
  const processedBytes = job.processed_bytes || 0;
  const deduplicatedBytes = job.deduplicated_bytes || 0;
  const newlyUploadedBytes = Math.max(0, processedBytes - deduplicatedBytes);
  const dedupPercentage = processedBytes > 0 ? Math.min(100, Math.round((deduplicatedBytes / processedBytes) * 100)) : 0;
  const byteProgressPercent = totalBytes > 0
    ? Math.min(Math.round((processedBytes / totalBytes) * 100), 100)
    : (job.total_files > 0 ? Math.min(Math.round((job.processed_files / job.total_files) * 100), 100) : 0);

  const tabs: readonly TabItem<BackupDashboardTab>[] = [
    { value: 'overview', label: t('backup.tabOverview') },
    { value: 'runs', label: `${t('backup.tabRuns')} (${runs.length})` },
    { value: 'snapshots', label: t('backup.tabSnapshots') },
  ];

  return (
    <div className="space-y-6">
      {/* Header */}
      <TransferDetailHeader
        backLabel={t('nav.overview')}
        onBack={onBack}
        title={t('backup.dashboardTitle')}
        id={job.id}
        actions={
          <div className="flex flex-wrap items-center gap-2">
            {!job.imported && (
              <>
                <Button
                  variant="primary"
                  size="sm"
                  loading={actionLoading === 'run'}
                  disabled={!canRun || actionLoading !== null}
                  onClick={() => void handleAction('run')}
                >
                  <PlayIcon className="size-4" aria-hidden="true" />
                  <span>{t('backup.run')}</span>
                </Button>

                <Button
                  variant="secondary"
                  size="sm"
                  loading={toggleAction !== null && actionLoading === toggleAction}
                  disabled={actionLoading !== null || toggleAction === null}
                  onClick={() => { if (toggleAction) void handleAction(toggleAction); }}
                >
                  {toggleAction === 'resume' ? (
                    <PlayIcon className="size-4" aria-hidden="true" />
                  ) : (
                    <PauseIcon className="size-4" aria-hidden="true" />
                  )}
                  <span>{toggleAction === 'resume' ? t('backup.resume') : t('backup.pause')}</span>
                </Button>

                <Button variant="secondary" size="sm" onClick={() => setIsEditing(true)}>
                  <PencilIcon className="size-4" aria-hidden="true" />
                  <span>{t('backup.edit')}</span>
                </Button>
              </>
            )}

            {/* Stays available for a deletion that waits because it cannot read its credentials. */}
            <Button variant="secondary" size="sm" disabled={isRunning || job.status === 'IMPORTING'} onClick={() => setIsReplacingCredentials(true)}>
              <KeyIcon className="size-4" aria-hidden="true" />
              <span>{t('backup.credentialsReplace')}</span>
            </Button>

            <Button
              variant="danger"
              size="sm"
              disabled={actionLoading !== null || job.status === 'DELETING'}
              onClick={() => void handleDelete()}
            >
              <TrashIcon className="size-4" aria-hidden="true" />
              <span>{t(job.imported ? 'backup.removeImport' : 'backup.deleteRepository')}</span>
            </Button>
          </div>
        }
      />

      {/* Endpoints representation */}
      <TransferEndpoints
        sourceLabel={t('migrations.source')}
        targetLabel={t('migrations.target')}
        oauthLabel={t('migrations.oauth')}
        sourceProvider={job.source_provider}
        sourceUrl={job.source_url || undefined}
        selectedPaths={job.selected_paths}
        targetProvider={job.target_provider}
        targetUrl={job.target_url || undefined}
        targetDir={job.target_dir}
      />

      {/* Tabs */}
      <Tabs
        label={t('backup.dashboardTitle')}
        items={tabs}
        value={activeTab}
        onChange={(tab) => {
          setActiveTab(tab);
          if (tab === 'runs') void fetchRuns();
        }}
      >
        {/* Tab 1: Overview */}
        {activeTab === 'overview' && (
          <div className="space-y-6 pt-4">
            {/* Live Progress Card (shown when active) */}
            {isRunning && (
              <div className="space-y-4">
                <div className="flex items-center justify-between">
                  <div className="flex items-center gap-2">
                    <StatusBadge status={badgeStatus} size="sm" />
                    <h3 className="text-sm font-bold text-[var(--color-text-primary)]">
                      {job.status === 'SCANNING'
                        ? t('backup.scanningPhase')
                        : job.status === 'VERIFYING'
                        ? t('backup.verifyingPhase')
                        : job.status === 'WAITING_RATE_LIMIT'
                        ? t('backup.waitingRateLimitPhase')
                        : t('backup.runningPhase')}
                    </h3>
                  </div>
                </div>

                <TransferProgress
                  progress={byteProgressPercent}
                  rate={`${formatBytes(speed)}/s`}
                  transferred={totalBytes > 0 ? `${formatBytes(processedBytes)} / ${formatBytes(totalBytes)}` : `${job.processed_files} / ${job.total_files}`}
                  remaining={eta}
                  labels={{
                    progress: t('dashboard.progress'),
                    transferRate: t('dashboard.transferRate'),
                    transferred: t('dashboard.transferred'),
                    remaining: t('dashboard.remaining'),
                  }}
                />
              </div>
            )}

            {/* Provider Rate Limit Waiting Banner */}
            {job.status === 'WAITING_RATE_LIMIT' && (
              <div role="status">
                <Banner
                  status="info"
                  title={t('backup.waitingRateLimitTitle')}
                  description={
                    job.resume_after
                      ? t('backup.waitingRateLimitNextAttempt', { time: formatDateTime(job.resume_after) })
                      : t('backup.waitingRateLimitAutoResume')
                  }
                />
              </div>
            )}

            {/* Error Message */}
            {typeof job.error_code === 'string' && job.error_code.trim() !== '' && (
              <div role="alert">
                <Banner status="error" title={translateApiError(job.error_code)} />
              </div>
            )}

            {job.imported && job.status !== 'IMPORT_FAILED' && (
              <div role="status">
                <Banner status="info" title={t(job.status === 'IMPORTING' ? 'backup.importRunning' : 'backup.importedTitle')} description={t('backup.importedHint')} />
              </div>
            )}

            {/* Info Grid */}
            <div className="grid grid-cols-1 gap-6 md:grid-cols-2">
              {/* Schedule Card */}
              {!job.imported && (
                <Card padding={5}>
                  <div className="space-y-4">
                    <div className="flex items-center gap-2 border-b border-[var(--color-border)] pb-2.5">
                      <CalendarDaysIcon className="size-4 text-[var(--color-text-secondary)]" aria-hidden="true" />
                      <h3 className="font-display text-xs font-semibold uppercase tracking-wider text-[var(--color-text-primary)]">
                        {t('backup.nextSchedule')}
                      </h3>
                    </div>

                  <div className="space-y-3 text-xs">
                    <div>
                      <span className="text-[var(--color-text-muted)]">{t('backup.scheduleSummary')}:</span>
                      <p className="mt-0.5 text-sm font-semibold text-[var(--color-text-primary)]">
                        {formatCronHuman(job.cron_expression, t)}
                      </p>
                      <p className="mt-0.5 text-[10px] text-[var(--color-text-muted)]">
                        {job.timezone} · {job.cron_expression}
                      </p>
                    </div>

                    <div className="flex justify-between border-t border-[var(--color-border-light)] pt-2.5">
                      <span className="text-[var(--color-text-muted)]">{t('backup.lastRun')}:</span>
                      <span className="font-medium text-[var(--color-text-primary)]">
                        {job.last_run_at ? formatDateTime(job.last_run_at) : t('common.never')}
                      </span>
                    </div>

                    {job.last_run_status && (
                      <div className="flex justify-between border-t border-[var(--color-border)] pt-2.5">
                        <span className="text-[var(--color-text-secondary)]">{t('migrations.status')}:</span>
                        <StatusBadge status={job.last_run_status} size="sm" />
                      </div>
                    )}
                  </div>
                  </div>
                </Card>
              )}

              {/* Repository Statistics Card */}
              <Card padding={5}>
                <div className="space-y-4">
                  <div className="flex items-center gap-2 border-b border-[var(--color-border)] pb-2.5">
                    <CircleStackIcon className="size-4 text-[var(--color-text-secondary)]" aria-hidden="true" />
                    <h3 className="font-display text-xs font-semibold uppercase tracking-wider text-[var(--color-text-primary)]">
                      {t('backup.repositoryStats')}
                    </h3>
                  </div>

                <div className="space-y-2.5 text-xs">
                  <div className="flex justify-between">
                    <span className="text-[var(--color-text-muted)]">{t('backup.totalFilesCount')}:</span>
                    <span className="font-semibold text-[var(--color-text-primary)]">
                      {job.total_files}
                    </span>
                  </div>

                  <div className="flex justify-between border-t border-[var(--color-border-light)] pt-2">
                    <span className="text-[var(--color-text-muted)]">{t('backup.snapshotVolume')}:</span>
                    <span className="font-semibold text-[var(--color-text-primary)]">
                      {formatBytes(processedBytes)}
                    </span>
                  </div>

                  {!job.imported && (
                    <>
                      <div className="flex justify-between border-t border-[var(--color-border-light)] pt-2">
                        <span className="text-[var(--color-text-muted)]">{t('backup.dedupSavings')}:</span>
                        <span className="font-semibold text-[var(--color-success-text)]">
                          {formatBytes(deduplicatedBytes)} ({formatPercent(dedupPercentage)})
                        </span>
                      </div>

                      <div className="flex justify-between border-t border-[var(--color-border-light)] pt-2">
                        <span className="text-[var(--color-text-muted)]">{t('backup.newlyUploaded')}:</span>
                        <span className="font-semibold text-[var(--color-text-primary)]">
                          {formatBytes(newlyUploadedBytes)}
                        </span>
                      </div>

                      <div className="flex justify-between border-t border-[var(--color-border-light)] pt-2">
                        <span className="text-[var(--color-text-muted)]">{t('backup.retentionLimit')}:</span>
                        <span className="font-semibold text-[var(--color-text-primary)]">
                          {t('backup.retentionCountValue', { count: job.retention_count })}
                        </span>
                      </div>

                      <div className="flex justify-between border-t border-[var(--color-border)] pt-2">
                        <span className="text-[var(--color-text-secondary)]">{t('backup.threads')}:</span>
                        <span className="font-semibold text-[var(--color-text-primary)]">
                          {job.threads}
                        </span>
                      </div>
                    </>
                  )}
                </div>
                </div>
              </Card>

              {/* Encryption Card */}
              <div className="md:col-span-2">
                <Card padding={5}>
                  <div className="space-y-4">
                    <div className="flex items-center gap-2 border-b border-[var(--color-border)] pb-2.5">
                      <LockClosedIcon className="size-4 text-[var(--color-text-secondary)]" aria-hidden="true" />
                      <h3 className="font-display text-xs font-semibold uppercase tracking-wider text-[var(--color-text-primary)]">
                        {t('backup.encryption')}
                      </h3>
                      <BackupEncryptionBadge encrypted={job.encrypted} />
                    </div>
                    <div className="flex flex-wrap items-center justify-between gap-4">
                      <div className="max-w-prose space-y-2 text-sm text-[var(--color-text-secondary)]">
                        <p>{job.encrypted === null ? translateApiError('BACKUP_REPOSITORY_FORMAT_UNSUPPORTED') : t(job.encrypted ? 'backup.passphraseCardHint' : 'backup.moveToEncryption')}</p>
                        {job.encrypted === true && !job.imported && (
                          <p>
                            {job.catalog_copied_at
                              ? t('backup.recoveryCopyStored', { time: formatDateTime(job.catalog_copied_at) })
                              : t('backup.recoveryCopyMissing')}
                            {job.catalog_copied_at && !!job.catalog_omitted_snapshots && ` ${t('backup.recoveryCopyOmitted', { count: job.catalog_omitted_snapshots })}`}
                          </p>
                        )}
                        {job.encrypted === false && <p>{t('backup.databaseNeeded')}</p>}
                      </div>
                      {job.encrypted && (
                        <div className="flex flex-wrap gap-2">
                          <Button variant="secondary" size="sm" disabled={['DELETING', 'IMPORTING', 'IMPORT_FAILED'].includes(job.status)} onClick={() => setPassphraseDialog('test')}>
                            {t('backup.testPassphrase')}
                          </Button>
                          {!job.imported && (
                            <Button variant="secondary" size="sm" disabled={job.status === 'DELETING'} onClick={() => setPassphraseDialog('change')}>
                              {t('backup.changePassphrase')}
                            </Button>
                          )}
                        </div>
                      )}
                    </div>
                  </div>
                </Card>
              </div>
            </div>
          </div>
        )}

        {/* Tab 2: Runs History */}
        {activeTab === 'runs' && (
          <div className="space-y-4 pt-4">
            <div className="flex items-center justify-between">
              <h3 className="text-sm font-bold text-[var(--color-text-primary)]">{t('backup.runsTitle')}</h3>
              <Button variant="secondary" size="sm" loading={runsLoading} onClick={() => void fetchRuns()} title={t('common.refresh')}>
                <ArrowPathIcon className="size-3.5" aria-hidden="true" />
                <span>{t('common.refresh')}</span>
              </Button>
            </div>

            {runsLoading && runs.length === 0 ? (
              <div className="py-12 text-center text-xs text-[var(--color-text-secondary)]">
                {t('common.loading')}
              </div>
            ) : runs.length === 0 ? (
              <Card padding={6}>
                <EmptyState title={t('backup.noRuns')} isCompact />
              </Card>
            ) : (
              <div className="overflow-x-auto">
                <table className="ui-responsive-table w-full border-collapse text-left">
                  <thead>
                    <tr className="border-b border-[var(--color-border)]/60 text-[10px] font-bold uppercase tracking-wider text-[var(--color-text-muted)]">
                      <th className="px-3 py-3">#</th>
                      <th className="px-3 py-3">{t('backup.trigger')}</th>
                      <th className="px-3 py-3">{t('migrations.status')}</th>
                      <th className="px-3 py-3">{t('backup.duration')}</th>
                      <th className="px-3 py-3">{t('migrations.files')}</th>
                      <th className="px-3 py-3">{t('backup.snapshotVolume')}</th>
                      <th className="px-3 py-3">{t('backup.savedDeduplication')}</th>
                      <th className="px-3 py-3">{t('backup.newlyUploaded')}</th>
                      <th className="px-3 py-3">{t('migrations.createdAt')}</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-[var(--color-border-light)] text-xs">
                    {runs.map((run) => {
                      const startTime = run.started_at ? new Date(run.started_at).getTime() : 0;
                      const endTime = run.finished_at ? new Date(run.finished_at).getTime() : 0;
                      const durationMs = startTime > 0 && endTime > startTime ? endTime - startTime : 0;
                      const newlyUploaded = Math.max(0, (run.processed_bytes || 0) - (run.deduplicated_bytes || 0));
                      const triggerLabel = run.trigger === 'manual'
                        ? t('backup.triggerManual')
                        : run.trigger === 'schedule'
                        ? t('backup.triggerSchedule')
                        : run.trigger === 'catch_up'
                        ? t('backup.triggerCatchUp')
                        : run.trigger;

                      return (
                        <tr key={run.id} className="hover:bg-[var(--color-bg-tertiary)]">
                          <td data-label="#" className="px-3 py-3 text-[var(--color-text-muted)]">
                            #{run.generation}
                          </td>
                          <td data-label={t('backup.trigger')} className="px-3 py-3 font-medium text-[var(--color-text-primary)]">
                            {triggerLabel}
                          </td>
                          <td data-label={t('migrations.status')} className="px-3 py-3">
                            <StatusBadge status={run.state} size="sm" />
                            {run.state === 'WAITING_RATE_LIMIT' && run.resume_after && (
                              <p className="mt-1 text-[10px] text-[var(--color-text-muted)]">
                                {t('migrations.nextAttempt', { time: formatDateTime(run.resume_after) })}
                              </p>
                            )}
                            {run.error_code && (
                              <p className="mt-1 max-w-48 truncate text-[10px] text-[var(--color-error-text)]" title={translateApiError(run.error_code)}>
                                {translateApiError(run.error_code)}
                              </p>
                            )}
                          </td>
                          <td data-label={t('backup.duration')} className="px-3 py-3 text-[var(--color-text-muted)]">
                            {durationMs > 0 ? formatDuration(durationMs / 1000, t) : '—'}
                          </td>
                          <td data-label={t('migrations.files')} className="px-3 py-3 text-[var(--color-text-secondary)]">
                            {t('migrations.filesCount', { processed: run.processed_files, total: run.total_files })}
                            {run.failed_files > 0 && (
                              <span className="ml-1 text-[var(--color-error-text)]">
                                ({run.failed_files} {t('dashboard.failed')})
                              </span>
                            )}
                          </td>
                          <td data-label={t('backup.snapshotVolume')} className="px-3 py-3 text-[var(--color-text-primary)]">
                            {formatBytes(run.processed_bytes)}
                          </td>
                          <td data-label={t('backup.savedDeduplication')} className="px-3 py-3 text-[var(--color-success-text)]">
                            {formatBytes(run.deduplicated_bytes)}
                          </td>
                          <td data-label={t('backup.newlyUploaded')} className="px-3 py-3 text-[var(--color-text-secondary)]">
                            {formatBytes(newlyUploaded)}
                          </td>
                          <td data-label={t('migrations.createdAt')} className="px-3 py-3 text-[10px] text-[var(--color-text-muted)]">
                            {formatDateTime(run.created_at)}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        )}

        {/* Tab 3: Snapshots Browser */}
        {activeTab === 'snapshots' && (
          <div className="pt-4">
            <BackupSnapshotBrowser
              jobID={backupId}
              encrypted={job.encrypted === true}
              isMailBackup={job.resource_type === 'mails' || isMailProvider(job.source_provider)}
              onBack={() => setActiveTab('overview')}
            />
          </div>
        )}
      </Tabs>

      {passphraseDialog === 'test' && <TestPassphraseDialog backupId={backupId} onClose={() => setPassphraseDialog(null)} />}
      {passphraseDialog === 'change' && <ChangePassphraseDialog backupId={backupId} onClose={() => setPassphraseDialog(null)} />}

      {isReplacingCredentials && <ReplaceCredentialsDialog job={job} onClose={() => setIsReplacingCredentials(false)} />}

      {/* Edit Modal */}
      {isEditing && (
        <EditBackupModal
          job={job}
          onClose={() => setIsEditing(false)}
          onSuccess={(updated) => {
            setJob(updated);
            void fetchRuns();
          }}
        />
      )}
    </div>
  );
}
