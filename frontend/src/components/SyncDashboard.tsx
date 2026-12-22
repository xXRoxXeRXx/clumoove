import { useState, useEffect, useRef } from 'react';
import { Banner } from '@astryxdesign/core/Banner';
import { Card } from '@astryxdesign/core/Card';
import { isOAuthProvider, type SyncJob } from '../types';
import { useTranslation } from 'react-i18next';
import { useFormat, formatDuration } from '../utils/format';
import { useApiError } from '../utils/apiError';
import { useToast } from '../contexts/useToast';
import { useTransferMetrics } from '../hooks/useTransferMetrics';
import {
  decodeJobListDetailFrame,
  useLiveTransferDetail,
  type LiveTransferDetailAdapter,
} from '../hooks/useLiveTransferDetail';
import { useSliderCommit } from '../hooks/useSliderCommit';
import { Badge } from './Badge';
import { Button } from './Button';
import { StatusBadge } from './StatusBadge';
import { apiErrorMessage } from '../utils/apiClient';
import { downloadCsvReport } from '../utils/downloadReport';
import { downloadSyncReport, getSync, pauseSync, reauthenticateSync, resumeSync, startSync, syncErrorsUrl, syncStreamUrl, updateSyncBandwidth, updateSyncThreads } from '../api/sync';
import { useOAuthPopup } from '../hooks/useOAuthPopup';
import { logger } from '../utils/logger';
import { isAuthFailureError } from '../utils/authFailure';
import { canPerform, pauseResumeAction } from '../utils/jobActions';
import { ErrorOverview } from './ErrorOverview';
import { TransferDetailHeader } from './TransferDetailHeader';
import { TransferProgress } from './TransferProgress';
import { TransferEndpoints } from './TransferEndpoints';
import { ActiveTransfersPanel, TransferStatusPanel } from './TransferRunSummary';
import { LoadingIndicator } from './LoadingIndicator';
import { EditSyncModal } from './EditSyncModal';
import { BANDWIDTH_OPTIONS, bandwidthIndexToValue, getBandwidthLabel, valueToBandwidthIndex } from '../utils/bandwidth';
import {
  AdjustmentsHorizontalIcon,
  ArrowLeftIcon,
  ClockIcon,
  PencilIcon,
} from './icons';

interface SyncDashboardProps {
  syncId: string;
  apiUrl: string;
  onBack: () => void;
}

const syncDetailAdapter: LiveTransferDetailAdapter<SyncJob> = {
  fetchSnapshot: (syncId, signal) => getSync<SyncJob>({ syncId, signal }),
  streamUrl: () => syncStreamUrl(),
  eventName: 'sync_jobs',
  decodeFrame: decodeJobListDetailFrame,
  loadFailureKey: 'sync.loadFailed',
};

export function SyncDashboard({ syncId, apiUrl, onBack }: SyncDashboardProps) {
  const [actionLoading, setActionLoading] = useState<boolean>(false);
  const [isEditing, setIsEditing] = useState<boolean>(false);
  const [threads, setThreads] = useState<number>(8);
  const [threadsLoading, setThreadsLoading] = useState<boolean>(false);
  const [bandwidthLimit, setBandwidthLimit] = useState<number>(0);
  const [bandwidthLoading, setBandwidthLoading] = useState<boolean>(false);
  const [reauthRole, setReauthRole] = useState<'source' | 'target' | ''>('');
  const [now, setNow] = useState<number>(() => Date.now());
  const threadsDraggingRef = useRef<boolean>(false);
  const bandwidthDraggingRef = useRef<boolean>(false);

  const { t } = useTranslation();
  const { formatBytes, formatDateTime } = useFormat();
  const translateApiError = useApiError();
  const toast = useToast();
  const { openOAuthPopup } = useOAuthPopup(apiUrl);
  const { speed, eta, updateMetrics } = useTransferMetrics();

  const {
    item: job,
    loading,
    error,
    setItem: setJob,
  } = useLiveTransferDetail({
    id: syncId,
    adapter: syncDetailAdapter,
    onItem: updateMetrics,
  });

  useEffect(() => {
    const timer = setInterval(() => {
      setNow(Date.now());
    }, 10000);
    return () => clearInterval(timer);
  }, []);

  useEffect(() => {
    if (job?.threads !== undefined && !threadsDraggingRef.current) {
      setThreads(job.threads);
    }
  }, [job?.threads]);

  useEffect(() => {
    if (job?.bandwidth_limit_mbps !== undefined && !bandwidthDraggingRef.current) {
      setBandwidthLimit(job.bandwidth_limit_mbps);
    }
  }, [job?.bandwidth_limit_mbps]);

  const commitThreadsChange = async (value: number) => {
    setThreadsLoading(true);
    try {
      const result = await updateSyncThreads({ syncId, threads: value });
      if (result.ok === false) {
        toast(apiErrorMessage(result, translateApiError, t('dashboard.threadsFailed')), 'error');
        if (job?.threads !== undefined) setThreads(job.threads);
      }
    } catch (err) {
      logger.error('Failed to update sync thread count', err);
      toast(t('dashboard.threadsFailed'), 'error');
      if (job?.threads !== undefined) setThreads(job.threads);
    } finally {
      setThreadsLoading(false);
    }
  };

  const commitBandwidthChange = async (value: number) => {
    setBandwidthLoading(true);
    try {
      const result = await updateSyncBandwidth({ syncId, limitMbps: value });
      if (result.ok === false) {
        toast(apiErrorMessage(result, translateApiError, t('dashboard.bandwidthFailed')), 'error');
        setBandwidthLimit(job?.bandwidth_limit_mbps ?? 0);
      }
    } catch (err) {
      logger.error('Failed to update sync bandwidth limit', err);
      toast(t('dashboard.bandwidthFailed'), 'error');
      setBandwidthLimit(job?.bandwidth_limit_mbps ?? 0);
    } finally {
      setBandwidthLoading(false);
    }
  };

  const threadsHandlers = useSliderCommit(threadsDraggingRef, (value) => void commitThreadsChange(value));
  const bandwidthHandlers = useSliderCommit(bandwidthDraggingRef, (index) => void commitBandwidthChange(bandwidthIndexToValue(index)));

  const handleTriggerStart = async () => {
    setActionLoading(true);
    try {
      const result = await startSync({ syncId });
      if (result.ok === false) {
        throw new Error(apiErrorMessage(result, translateApiError, t('sync.startFailed')));
      }
    } catch (err: unknown) {
      toast(err instanceof Error ? err.message : t('sync.startFailed'), 'error');
    } finally {
      setActionLoading(false);
    }
  };

  const handleReauth = (role: 'source' | 'target') => {
    if (!job) return;
    const provider = role === 'source' ? job.source_provider : job.target_provider;
    if (!isOAuthProvider(provider)) return;
    setActionLoading(true);
    openOAuthPopup(provider, `sync-reauth-${syncId}-${role}`, {
      onSuccess: async (msg) => {
        try {
          const result = await reauthenticateSync({ syncId, role, accessToken: msg.token, refreshToken: msg.refreshToken, expiresIn: msg.expiresIn });
          if (result.ok === false) {
            throw new Error(apiErrorMessage(result, translateApiError, t('sync.startFailed')));
          }
          setReauthRole('');
          await handleTriggerStart();
        } catch (err) {
          toast(err instanceof Error ? err.message : t('sync.startFailed'), 'error');
        } finally {
          setActionLoading(false);
        }
      },
      onError: (code) => { toast(translateApiError(code), 'error'); setActionLoading(false); },
    });
  };

  const handlePause = async () => {
    setActionLoading(true);
    try {
      const result = await pauseSync({ syncId });
      if (result.ok === false) {
        throw new Error(apiErrorMessage(result, translateApiError, t('sync.pauseFailed')));
      }
    } catch (err: unknown) {
      toast(err instanceof Error ? err.message : t('sync.pauseFailed'), 'error');
    }

    finally {
      setActionLoading(false);
    }
  };

  const handleResume = async () => {
    setActionLoading(true);
    try {
      const result = await resumeSync({ syncId });
      if (result.ok === false) {
        throw new Error(apiErrorMessage(result, translateApiError, t('sync.resumeFailed')));
      }
    } catch (err: unknown) {
      toast(err instanceof Error ? err.message : t('sync.resumeFailed'), 'error');
    }
    finally {
      setActionLoading(false);
    }
  };

  const handleDownloadReport = async (e?: React.MouseEvent) => {
    e?.preventDefault();
    await downloadCsvReport({
      fetchReport: () => downloadSyncReport({ syncId }),
      filename: `sync_report_${syncId}.csv`,
      translateApiError,
      fallbackMessage: t('dashboard.downloadFailed'),
      logContext: 'Failed to download sync report',
      onError: (message) => toast(message, 'error'),
    });
  };

  if (loading) {
    return (
      <div className="flex flex-col items-center justify-center py-20 gap-4">
        <LoadingIndicator label={t('common.loading')} />
      </div>
    );
  }

  if (error || !job) {
    return (
      <div className="space-y-4">
        <Button variant="secondary" onClick={onBack}>
          <ArrowLeftIcon className="h-4 w-4" aria-hidden="true" />
          {t('common.back')}
        </Button>
        <div role="alert">
          <Banner status="error" title={error || t('sync.notFound')} />
        </div>
      </div>
    );
  }

  const totalBytes = job?.total_bytes || 0;
  const processedBytes = job?.processed_bytes || 0;
  const liveBytes = typeof job?.live_bytes === 'number' ? job.live_bytes : processedBytes;
  const effectiveBytesDisplay = totalBytes > 0
    ? Math.min(totalBytes, Math.max(processedBytes, liveBytes))
    : processedBytes;
  const byteProgressPercent = totalBytes > 0
    ? Math.min(Math.round((effectiveBytesDisplay / totalBytes) * 100), 100)
    : (job?.total_files && job.total_files > 0
        ? Math.min(Math.round((job.processed_files / job.total_files) * 100), 100)
        : (job?.status === 'IDLE' || job?.status === 'COMPLETED' ? 100 : 0));

  const toggleAction = pauseResumeAction(job);
  const canStart = canPerform(job, 'start');
  const isAuthFailure = job.status === 'FAILED' && isAuthFailureError(job.error_message);
  const oauthReauthRoles = (['source', 'target'] as const).filter((role) =>
    isOAuthProvider(role === 'source' ? job.source_provider : job.target_provider),
  );
  const selectedReauthRole = oauthReauthRoles.length === 1 ? oauthReauthRoles[0] : reauthRole;
  const canReauthenticate = isAuthFailure && oauthReauthRoles.length > 0;

  return (
    <div className="w-full space-y-6">
      <Card padding={6}>
        <div className="space-y-6">
          <TransferDetailHeader backLabel={t('common.back')} onBack={onBack} title={t('sync.syncJobDetail')} id={job.id} actions={
            <>
              {canPerform(job, 'edit_scope') && (
                <Button
                  variant="secondary"
                  size="sm"
                  disabled={actionLoading}
                  onClick={() => setIsEditing(true)}
                  aria-label={t('sync.editScope')}
                  title={t('sync.editScope')}
                >
                  <PencilIcon className="h-4 w-4" aria-hidden="true" />
                  <span>{t('sync.edit')}</span>
                </Button>
              )}

              {toggleAction === 'resume' ? (
                <Button variant="primary" size="sm" disabled={actionLoading} onClick={handleResume}>
                  {t('sync.resume')}
                </Button>
              ) : toggleAction === 'pause' ? (
                <Button variant="secondary" size="sm" disabled={actionLoading} onClick={handlePause}>
                  {t('sync.pause')}
                </Button>
              ) : null}

              {canStart && (canReauthenticate ? (
                <>
                  {oauthReauthRoles.length > 1 && (
                    <div className="flex items-center gap-2 text-xs font-medium text-[var(--color-text-secondary)]">
                      <label htmlFor="sync-reauth-endpoint">{t('sync.reauthenticateEndpoint')}</label>
                      <select
                        id="sync-reauth-endpoint"
                        value={reauthRole}
                        onChange={(event) => setReauthRole(event.target.value as 'source' | 'target' | '')}
                        disabled={actionLoading}
                        className="ui-input px-2 py-1 text-xs disabled:opacity-50"
                      >
                        <option value="">{t('sync.reauthenticateEndpointPlaceholder')}</option>
                        {oauthReauthRoles.map((role) => (
                          <option key={role} value={role}>
                            {role === 'source'
                              ? t('sync.reauthenticateSourceEndpoint', { provider: job.source_provider })
                              : t('sync.reauthenticateTargetEndpoint', { provider: job.target_provider })}
                          </option>
                        ))}
                      </select>
                    </div>
                  )}
                  <Button
                    variant="primary"
                    size="sm"
                    loading={actionLoading}
                    disabled={actionLoading || !selectedReauthRole}
                    onClick={() => {
                      if (selectedReauthRole) handleReauth(selectedReauthRole);
                    }}
                  >
                    {actionLoading && `${t('common.loading')} `}
                    {t('settings.connections.reauthenticate')}
                  </Button>
                </>
              ) : (
                <Button variant="primary" size="sm" loading={actionLoading} disabled={actionLoading} onClick={handleTriggerStart}>
                  {actionLoading && `${t('common.loading')} `}
                  {t('sync.syncNow')}
                </Button>
              ))}
            </>
          } />

        <div className="flex items-center gap-2.5">
          <StatusBadge status={job.status} />
          <Badge variant="muted" label={job.direction === 'two_way' ? t('sync.twoWay') : t('sync.oneWay')} />
        </div>

        {/* Live Transfer Progress (shown while a run is active or verifying) */}
        {(job.status === 'RUNNING' || job.status === 'INDEXING' || job.status === 'VERIFYING') && (
          <TransferProgress
            progress={job.status === 'VERIFYING'
              ? (job.total_files > 0 ? Math.min(100, Math.round(((job.verified_files || 0) / job.total_files) * 100)) : 0)
              : byteProgressPercent}
            rate={job.status === 'VERIFYING' ? undefined : `${formatBytes(speed)}/s`}
            transferred={job.status === 'VERIFYING'
              ? `${job.verified_files || 0} / ${job.total_files}`
              : (totalBytes > 0 ? `${formatBytes(effectiveBytesDisplay)} / ${formatBytes(totalBytes)}` : `${job.processed_files} / ${job.total_files}`)}
            remaining={job.status === 'VERIFYING' ? undefined : eta}
            labels={{
              progress: job.status === 'VERIFYING' ? t('dashboard.verifyingChecksums') : t('dashboard.progress'),
              transferRate: t('dashboard.transferRate'),
              transferred: job.status === 'VERIFYING' ? t('dashboard.verifiedFiles') : t('dashboard.transferred'),
              remaining: t('dashboard.remaining'),
            }}
          />
        )}

        <TransferEndpoints sourceLabel={t('migrations.source')} targetLabel={t('migrations.target')} oauthLabel={t('migrations.oauth')} sourceProvider={job.source_provider} sourceUrl={job.source_url} selectedPaths={job.selected_paths} targetProvider={job.target_provider} targetUrl={job.target_url} targetDir={job.target_dir} />

        {/* Active transfers and run status follow the migration-detail layout. */}
        <div className="grid grid-cols-1 gap-6 pt-2 md:grid-cols-2">
          <ActiveTransfersPanel title={t('sync.activeTransfersTitle', { count: job.active_files?.length || 0, threads })} activeFiles={job.active_files} runningLabel={t('dashboard.running')} emptyLabel={t('dashboard.noActiveTransfers')} />
          <TransferStatusPanel
            title={`${t('migrations.status')} & ${t('dashboard.progress')}`}
            rows={[
              { label: t('dashboard.filesTotal'), value: job.total_files },
              ...(job.status === 'VERIFYING' ? [{ label: t('dashboard.verifiedFiles'), value: `${job.verified_files || 0} / ${job.total_files}` }] : []),
              { label: t('sync.changedFiles'), value: job.changed_files, tone: 'success' as const },
              { label: t('sync.deletedFiles'), value: job.deleted_files },
              { label: t('dashboard.failed'), value: job.failed_files, tone: job.failed_files > 0 ? 'error' as const : 'default' as const },
            ]}
          />
        </div>

        {/* Timing, Schedule & Configuration Grid */}
        <div className="grid grid-cols-1 md:grid-cols-2 gap-6 pt-2">
          {/* Column 1: Schedule & Timing */}
          {(() => {
            let nextRunLabel = t('sync.neverRun');
            if (job.status === 'PAUSED') {
              nextRunLabel = t('sync.statusPaused');
            } else if (job.next_run_at) {
              const nextRunMs = new Date(job.next_run_at).getTime();
              const diffMs = nextRunMs - now;

              if (diffMs <= 0) {
                nextRunLabel = t('sync.nextRunDueNow');
              } else {
                const diffSec = Math.round(diffMs / 1000);
                const formattedDuration = formatDuration(diffSec, t);
                nextRunLabel = t('sync.nextRunDueIn', { duration: formattedDuration });
              }
            }

            return (
              <Card padding={5}>
                <div className="space-y-4">
                  <div className="flex items-center gap-2 border-b border-[var(--color-border)] pb-2.5">
                    <ClockIcon className="h-4 w-4 text-[var(--color-text-secondary)]" aria-hidden="true" />
                    <h3 className="font-display font-semibold text-xs text-[var(--color-text-primary)] uppercase tracking-wider">
                      {t('sync.lastRun')} & {t('sync.nextRun')}
                    </h3>
                  </div>

                  <div className="space-y-3">
                    <Card variant="muted" padding={3}>
                      <span className="text-xs text-[var(--color-text-secondary)] block">{t('sync.nextRun')}</span>
                      <span className="font-display font-semibold text-base text-[var(--color-text-primary)] mt-0.5 block">
                        {nextRunLabel}
                      </span>
                      <span className="text-xs text-[var(--color-text-secondary)] mt-0.5 block">
                        {t('sync.interval')}: {job.interval_minutes >= 60 && job.interval_minutes % 60 === 0 ? `${job.interval_minutes / 60} ${job.interval_minutes / 60 === 1 ? t('sync.hour') : t('sync.hours')}` : `${job.interval_minutes} ${t('sync.minutes')}`}
                      </span>
                    </Card>

                    <Card variant="muted" padding={3}>
                      <span className="text-xs text-[var(--color-text-secondary)] block">{t('sync.lastRun')}</span>
                      <span className="font-display font-semibold text-xs text-[var(--color-text-primary)] mt-0.5 block">
                        {job.last_run_at ? formatDateTime(job.last_run_at) : t('sync.neverRun')}
                      </span>
                      {job.last_run_at && (
                        <span className="text-xs text-[var(--color-text-secondary)] mt-0.5 block">
                          {job.failed_files > 0
                            ? t('sync.lastRunErrors', { count: job.failed_files })
                            : job.changed_files > 0
                            ? t('sync.lastRunUpdated', { count: job.changed_files })
                            : t('sync.lastRunNoChanges')}
                        </span>
                      )}
                    </Card>
                  </div>
                </div>
              </Card>
            );
          })()}

          {/* Column 2: Configuration Rules & Performance */}
          <Card padding={5}>
            <div className="space-y-4 flex flex-col justify-between h-full">
              <div className="space-y-4">
                <div className="flex items-center gap-2 border-b border-[var(--color-border)] pb-2.5">
                  <AdjustmentsHorizontalIcon className="h-4 w-4 text-[var(--color-text-secondary)]" aria-hidden="true" />
                  <h3 className="font-display font-semibold text-xs text-[var(--color-text-primary)] uppercase tracking-wider">
                    {t('sync.conflictStrategy')} & {t('dashboard.threads')}
                  </h3>
                </div>

                <div className="grid grid-cols-2 gap-3 text-xs">
                  <Card variant="muted" padding={3}>
                    <span className="text-xs text-[var(--color-text-secondary)] block">{t('sync.conflictStrategy')}</span>
                    <span className="font-semibold text-[var(--color-text-primary)] mt-0.5 block truncate">
                      {job.direction === 'one_way'
                        ? t('sync.conflictSourceWins')
                        : job.conflict_strategy === 'OVERWRITE'
                        ? t('sync.conflictSourceWins')
                        : job.conflict_strategy === 'RENAME'
                        ? t('sync.conflictKeepBoth')
                        : job.conflict_strategy === 'SKIP'
                        ? t('sync.conflictSkip')
                        : job.conflict_strategy}
                    </span>
                  </Card>

                  <Card variant="muted" padding={3}>
                    <span className="text-xs text-[var(--color-text-secondary)] block">{t('sync.deletePropagation')}</span>
                    <span className={`font-semibold mt-0.5 block ${job.delete_propagation ? 'text-[var(--color-text-error)]' : 'text-[var(--color-text-success)]'}`}>
                      {job.delete_propagation ? t('common.enabled') : t('common.disabled')}
                    </span>
                  </Card>
                </div>
              </div>

              {/* Integrated Threads Slider */}
              <Card variant="muted" padding={3}>
                <div className="space-y-2">
                  <div className="flex items-center justify-between">
                    <label htmlFor="sync-threads" className="text-xs font-semibold text-[var(--color-text-secondary)]">
                      {t('dashboard.threads')}
                    </label>
                    <span className="text-xs font-semibold text-[var(--color-text-primary)]">{threads}</span>
                  </div>
                  <input
                    id="sync-threads"
                    type="range"
                    min={1}
                    max={16}
                    step={1}
                    value={threads}
                    disabled={threadsLoading}
                    onChange={(e) => setThreads(Number(e.target.value))}
                    {...threadsHandlers}
                    className="w-full accent-[var(--color-text-primary)]"
                  />
                  <p className="text-xs text-[var(--color-text-secondary)] leading-relaxed">
                    {t('dashboard.threadsHint')}
                  </p>
                </div>
              </Card>

              <Card variant="muted" padding={3}>
                <div className="space-y-2">
                  <div className="flex items-center justify-between">
                    <label htmlFor="sync-bandwidth-limit" className="text-xs font-semibold text-[var(--color-text-secondary)]">
                      {t('dashboard.bandwidthLimit')}
                    </label>
                    <span className="text-xs font-semibold text-[var(--color-text-primary)]">
                      {getBandwidthLabel(bandwidthLimit, t('dashboard.unlimited'))}
                    </span>
                  </div>
                  <input
                    id="sync-bandwidth-limit"
                    type="range"
                    min={0}
                    max={BANDWIDTH_OPTIONS.length - 1}
                    step={1}
                    value={valueToBandwidthIndex(bandwidthLimit)}
                    disabled={bandwidthLoading}
                    onChange={(e) => setBandwidthLimit(bandwidthIndexToValue(Number(e.target.value)))}
                    {...bandwidthHandlers}
                    className="w-full accent-[var(--color-text-primary)]"
                  />
                  <p className="text-xs text-[var(--color-text-secondary)] leading-relaxed">
                    {bandwidthLimit === 0
                      ? t('fileBrowser.bandwidthUnlimited')
                      : t('fileBrowser.bandwidthHint', { limit: getBandwidthLabel(bandwidthLimit, t('dashboard.unlimited')) })}
                  </p>
                </div>
              </Card>
            </div>
          </Card>
        </div>

        <ErrorOverview
          endpoint={syncErrorsUrl({ syncId })}
          refreshKey={`${job.failed_files}-${job.last_run_at}-${job.status}`}
          onDownloadReport={job.failed_files > 0 || job.last_run_status === 'PARTIAL' || job.last_run_status === 'FAILED' ? handleDownloadReport : undefined}
        />

        {job.error_message && (
          <div role="alert">
            <Banner status="error" title={job.error_message} />
          </div>
        )}
        </div>
      </Card>

      {isEditing && job && (
        <EditSyncModal
          job={job}
          onClose={() => setIsEditing(false)}
          onSuccess={(updates, partial) => {
            setJob((currentJob) => currentJob ? { ...currentJob, ...updates } : currentJob);
            setIsEditing(false);
            toast(t(partial ? 'sync.partialUpdate' : 'sync.scopeUpdated'), partial ? 'info' : 'success');
          }}
        />
      )}
    </div>
  );
}
