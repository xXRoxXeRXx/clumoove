import React, { useState, useRef } from 'react';
import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';
import { Card } from '@astryxdesign/core/Card';
import { useFormat, type TFunc } from '../utils/format';
import { useApiError, useStoredError } from '../utils/apiError';
import { useConfirm } from '../contexts/useConfirm';
import { useToast } from '../contexts/useToast';
import { useTransferMetrics } from '../hooks/useTransferMetrics';
import { useLiveTransferDetail, type LiveTransferDetailAdapter } from '../hooks/useLiveTransferDetail';
import { useSliderCommit } from '../hooks/useSliderCommit';
import { Badge } from './Badge';
import { Button } from './Button';
import { StatusBadge } from './StatusBadge';
import { BANDWIDTH_OPTIONS, valueToBandwidthIndex, bandwidthIndexToValue, getBandwidthLabel } from '../utils/bandwidth';
import { apiErrorMessage } from '../utils/apiClient';
import { downloadCsvReport } from '../utils/downloadReport';
import { controlMigration, downloadMigrationReport, getMigration, migrationErrorsUrl, migrationStreamUrl, reauthenticateMigration, retryFailedMigration, startMigrationCatchUp, updateMigrationBandwidth, updateMigrationThreads } from '../api/migrations';
import { ErrorOverview } from './ErrorOverview';
import { LoadingIndicator } from './LoadingIndicator';
import { TransferDetailHeader } from './TransferDetailHeader';
import { TransferProgress } from './TransferProgress';
import { TransferEndpoints } from './TransferEndpoints';
import { ActiveTransfersPanel, TransferStatusPanel } from './TransferRunSummary';
import { useOAuthPopup } from '../hooks/useOAuthPopup';
import { logger } from '../utils/logger';
import { isAuthFailureError } from '../utils/authFailure';
import { isOAuthProvider, type JobAction } from '../types';
import { canPerform, pauseResumeAction } from '../utils/jobActions';
import {
  QueueListIcon,
  SignalIcon,
} from './icons';

interface DashboardProps {
  migrationId: string;
  apiUrl: string;
  onReset: () => void;
}

interface ResourceStats {
  total: number;
  processed: number;
  failed: number;
  skipped: number;
}

interface MigrationResourceStats {
  files?: ResourceStats;
  calendars?: ResourceStats;
  contacts?: ResourceStats;
  mails?: ResourceStats;
}

interface MailFolderReport {
  folder: string;
  found: number;
  transferred: number;
  skipped: number;
  failed: number;
}

interface ProgressData {
  id: string;
  status: string;
  allowed_actions?: JobAction[];
  total_files: number;
  total_bytes: number;
  processed_files: number;
  processed_bytes: number;
  live_bytes?: number;
  skipped_files: number;
  failed_files: number;
  verified_files?: number;
  resume_after?: string | null;
  error_message: string;
  active_file: string;
  active_files?: string[];
  threads?: number;
  bandwidth_limit_mbps?: number;
  resource_stats?: MigrationResourceStats;
  mail_folder_report?: MailFolderReport[];
  source_provider?: string;
  source_url?: string | null;
  target_provider?: string;
  target_url?: string | null;
  target_dir?: string;
  selected_paths?: string[];
  selected_calendars?: string[];
  selected_contacts?: string[];
  selected_mails?: string[];
  catch_up_available_until?: string | null;
  created_at?: string;
}

const sanitizeErrorMsg = (val: unknown): string => {
  if (typeof val === 'string') return val;
  if (val && typeof val === 'object' && 'String' in val && (val as { Valid?: boolean }).Valid) {
    return String((val as { String?: unknown }).String || '');
  }
  return '';
};

const normalizeMigrationDetail = (item: ProgressData): ProgressData => ({
  ...item,
  error_message: sanitizeErrorMsg(item.error_message),
});

const migrationDetailAdapter: LiveTransferDetailAdapter<ProgressData> = {
  fetchSnapshot: (migrationId, signal) => getMigration<ProgressData>({ migrationId, signal }),
  streamUrl: (migrationId) => migrationStreamUrl({ migrationId }),
  eventName: 'migration',
  normalizeSnapshot: normalizeMigrationDetail,
  decodeFrame: (eventData) => ({
    kind: 'update',
    item: normalizeMigrationDetail(JSON.parse(eventData) as ProgressData),
  }),
  loadFailureKey: 'dashboard.serverUnreachable',
  snapshotErrorMode: 'ignore',
  abortOnNamedError: true,
  maxRetryDelayMs: 16000,
  shouldStopStream: (item) =>
    item.status === 'COMPLETED' || item.status === 'COMPLETED_WITH_ERRORS' || item.status === 'FAILED',
};

const renderResourceSection = (title: string, stats: ResourceStats | undefined, t: TFunc) => {
  if (!stats || stats.total === 0) return null;
  const success = stats.processed;
  return (
    <div className="w-full mt-4 first:mt-0 first:border-t-0 first:pt-0 border-t border-[var(--color-border-light)] pt-4 text-[var(--color-text-muted)] text-left">
      <h5 className="font-bold text-[var(--color-text-secondary)] mb-2 uppercase tracking-wider text-[10px]">{title}</h5>
      <div className="flex justify-between items-center py-1 border-b border-[var(--color-border-light)]">
        <span>{t('dashboard.total')}:</span>
        <span className="font-bold text-[var(--color-text-primary)]">{stats.total}</span>
      </div>
      <div className="flex justify-between items-center py-1 border-b border-[var(--color-border-light)]">
        <span>{t('dashboard.success')}:</span>
        <span className="font-bold text-[var(--color-success-text)]">{success}</span>
      </div>
      <div className="flex justify-between items-center py-1 border-b border-[var(--color-border-light)]">
        <span>{t('dashboard.skipped')}:</span>
        <span className="font-bold text-[var(--color-text-primary)]">{stats.skipped}</span>
      </div>
      <div className="flex justify-between items-center py-1">
        <span>{t('dashboard.failed')}:</span>
        <span className={`font-bold ${stats.failed > 0 ? 'text-[var(--color-error-text)]' : 'text-[var(--color-text-secondary)]'}`}>
          {stats.failed}
        </span>
      </div>
    </div>
  );
};

export const Dashboard: React.FC<DashboardProps> = ({ migrationId, apiUrl, onReset }) => {
  const { t } = useTranslation();
  const { formatBytes, formatDate, formatDateTime, formatNumber } = useFormat();
  const translateApiError = useApiError();
  const translateStoredError = useStoredError();
  const confirm = useConfirm();
  const toast = useToast();
  const { openOAuthPopup } = useOAuthPopup(apiUrl);
  const { speed, eta, updateMetrics, reset: resetMetrics } = useTransferMetrics();

  const [controlLoading, setControlLoading] = useState<string | null>(null);
  const [bandwidthLimit, setBandwidthLimit] = useState<number>(0);
  const [bandwidthLoading, setBandwidthLoading] = useState<boolean>(false);
  const [threads, setThreads] = useState<number>(8);
  const [threadsLoading, setThreadsLoading] = useState<boolean>(false);
  const [reauthRole, setReauthRole] = useState<'source' | 'target' | ''>('');

  const threadsDraggingRef = useRef<boolean>(false);
  const bandwidthDraggingRef = useRef<boolean>(false);

  const {
    item: data,
    serverUnreachable,
    reconnect,
  } = useLiveTransferDetail({
    id: migrationId,
    adapter: migrationDetailAdapter,
    onItem: (payload) => {
      if (payload.bandwidth_limit_mbps !== undefined && !bandwidthDraggingRef.current) {
        setBandwidthLimit(payload.bandwidth_limit_mbps);
      }
      if (payload.threads !== undefined && !threadsDraggingRef.current) {
        setThreads(payload.threads);
      }
      updateMetrics(payload);
    },
    onReset: resetMetrics,
  });

  const handleDownloadReport = async (e?: React.MouseEvent) => {
    e?.preventDefault();
    await downloadCsvReport({
      fetchReport: () => downloadMigrationReport({ migrationId }),
      filename: `migration_report_${migrationId}.csv`,
      translateApiError,
      fallbackMessage: t('dashboard.downloadFailed'),
      logContext: 'Failed to download migration report',
      onError: (message) => toast(message, 'error'),
    });
  };

  const handleMigrationControl = async (action: 'pause' | 'resume' | 'cancel') => {
    if (action === 'cancel') {
      const ok = await confirm({ message: t('dashboard.cancelConfirm') });
      if (!ok) return;
    }

    setControlLoading(action);
    try {
      const result = await controlMigration({ migrationId, action });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('dashboard.actionFailed')));
      // Status is reflected by the migration SSE stream.
    } catch (err) {
      logger.error(`Failed to ${action} migration`, err);
      toast(t('dashboard.actionFailed', { msg: err instanceof Error ? err.message : String(err) }), 'error');
    } finally {
      setControlLoading(null);
    }
  };

  const commitBandwidthChange = async (value: number) => {
    setBandwidthLoading(true);
    try {
      const result = await updateMigrationBandwidth({ migrationId, limitMbps: value });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('dashboard.actionFailed')));
    } catch (err) {
      logger.error('Failed to update migration bandwidth limit', err);
      toast(t('dashboard.actionFailed', { msg: err instanceof Error ? err.message : String(err) }), 'error');
    } finally {
      setBandwidthLoading(false);
    }
  };

  const commitThreadsChange = async (value: number) => {
    setThreadsLoading(true);
    try {
      const result = await updateMigrationThreads({ migrationId, threads: value });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('dashboard.actionFailed')));
    } catch (err) {
      logger.error('Failed to update migration thread count', err);
      toast(t('dashboard.actionFailed', { msg: err instanceof Error ? err.message : String(err) }), 'error');
    } finally {
      setThreadsLoading(false);
    }
  };

  const handleRetryFailed = async (requestedReauthRole?: 'source' | 'target') => {
    const authFailed = data?.status === 'FAILED' && isAuthFailureError(data.error_message);
    const sourceIsOAuth = isOAuthProvider(data?.source_provider ?? '');
    const targetIsOAuth = isOAuthProvider(data?.target_provider ?? '');
    const role = sourceIsOAuth && targetIsOAuth
      ? requestedReauthRole
      : targetIsOAuth
        ? 'target'
        : sourceIsOAuth
          ? 'source'
          : undefined;
    const provider = role === 'source' ? data?.source_provider : data?.target_provider;
    if (authFailed && sourceIsOAuth && targetIsOAuth && !role) return;
    if (authFailed && role && provider && isOAuthProvider(provider)) {
      setControlLoading('retry');
      openOAuthPopup(provider, `migration-reauth-${migrationId}-${role}`, {
        onSuccess: async (msg) => {
          try {
            const result = await reauthenticateMigration({ migrationId, role, accessToken: msg.token, refreshToken: msg.refreshToken, expiresIn: msg.expiresIn });
            if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('dashboard.actionFailedMsg', { action: 'reauth' })));
            setReauthRole('');
            reconnect();
          } catch (err) { toast(err instanceof Error ? err.message : t('dashboard.actionFailedMsg', { action: 'reauth' }), 'error'); } finally { setControlLoading(null); }
        }, onError: (code) => { toast(translateApiError(code), 'error'); setControlLoading(null); },
      });
      return;
    }
    const ok = await confirm({ message: t('dashboard.retryConfirm') });
    if (!ok) return;

    setControlLoading('retry');
    try {
      const result = await retryFailedMigration({ migrationId });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('dashboard.actionFailed')));
      const resData = result.data;
      if (resData.success && resData.retried > 0) {
        reconnect();
      } else {
        toast(t('dashboard.noFailed'), 'info');
      }
    } catch (err) {
      logger.error('Failed to retry migration tasks', err);
      toast(t('dashboard.actionFailed', { msg: err instanceof Error ? err.message : String(err) }), 'error');
    } finally {
      setControlLoading(null);
    }
  };

  const handleCatchUp = async () => {
    setControlLoading('catch_up');
    try {
      const result = await startMigrationCatchUp({ migrationId });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('dashboard.catchUpFailed')));
      toast(t('dashboard.catchUpStarted'), 'info');
      reconnect();
    } catch (err) {
      logger.error('Failed to start migration catch-up run', err);
      toast(err instanceof Error ? err.message : t('dashboard.catchUpFailed'), 'error');
    } finally {
      setControlLoading(null);
    }
  };

  const threadsHandlers = useSliderCommit(threadsDraggingRef, (value) => void commitThreadsChange(value));
  const bandwidthHandlers = useSliderCommit(bandwidthDraggingRef, (index) => void commitBandwidthChange(bandwidthIndexToValue(index)));

  if (serverUnreachable) {
    return (
      <div className="flex flex-col items-center justify-center min-h-[400px] gap-4">
        <p className="font-sans text-sm font-semibold text-[var(--color-text-secondary)]">{t('dashboard.serverUnreachable')}</p>
        <p className="font-sans text-xs text-[var(--color-text-secondary)] text-center max-w-sm">
          {t('dashboard.serverUnreachableText')}
        </p>
        <Button variant="primary" size="sm" onClick={reconnect}>
          {t('common.retry')}
        </Button>
      </div>
    );
  }

  if (!data) {
    return (
      <div className="flex flex-col items-center justify-center min-h-[400px] gap-4">
        <LoadingIndicator label={t('common.loading')} />
      </div>
    );
  }

  // Calculated stats using live stream bytes for smooth progress
  const effectiveBytesDisplay = typeof data.live_bytes === 'number'
    ? Math.min(data.total_bytes, Math.max(data.processed_bytes, data.live_bytes))
    : data.processed_bytes;

  const byteProgressPercent = data.total_bytes > 0
    ? Math.min(Math.round((effectiveBytesDisplay / data.total_bytes) * 100), 100)
    : 0;

  const successFiles = Math.max(0, data.processed_files - data.failed_files - data.skipped_files);
  const isAuthFailure = data.status === 'FAILED' && isAuthFailureError(data.error_message);
  const oauthReauthRoles = (['source', 'target'] as const).filter((role) =>
    isOAuthProvider(role === 'source' ? data.source_provider ?? '' : data.target_provider ?? ''),
  );
  const selectedReauthRole = oauthReauthRoles.length === 1 ? oauthReauthRoles[0] : reauthRole;
  const canReauthenticate = isAuthFailure && oauthReauthRoles.length > 0;

  return (
    <div className="w-full space-y-6">
      <Card padding={6}>
        <div className="space-y-6">
          <TransferDetailHeader backLabel={t('common.back')} onBack={onReset} title={t('migrations.migrationJobDetail')} id={data.id} actions={
            <>
              {(() => {
                const toggleAction = pauseResumeAction(data);
                return toggleAction === 'resume' ? (
                  <Button variant="primary" size="sm" disabled={controlLoading !== null} onClick={() => handleMigrationControl('resume')}>
                    {t('dashboard.resume')}
                  </Button>
                ) : (
                  <Button variant="secondary" size="sm" disabled={controlLoading !== null || toggleAction === null} onClick={() => handleMigrationControl('pause')}>
                    {t('dashboard.pause')}
                  </Button>
                );
              })()}

              {data.status === 'WAITING_RATE_LIMIT' && data.allowed_actions?.includes('cancel') && (
                <Button variant="secondary" size="sm" disabled={controlLoading !== null} onClick={() => handleMigrationControl('cancel')}>
                  {t('dashboard.cancel')}
                </Button>
              )}

              {canPerform(data, 'catch_up') && (
                <Button
                  variant="primary"
                  size="sm"
                  loading={controlLoading === 'catch_up'}
                  disabled={controlLoading !== null}
                  onClick={() => void handleCatchUp()}
                >
                  {t('dashboard.catchUp')}
                </Button>
              )}

              {(data.status === 'COMPLETED' || data.status === 'COMPLETED_WITH_ERRORS' || data.status === 'FAILED') && (data.failed_files > 0 || data.processed_files < data.total_files) && (canReauthenticate ? (
                <>
                  {oauthReauthRoles.length > 1 && (
                    <div className="flex items-center gap-2 text-xs font-medium text-[var(--color-text-secondary)]">
                      <label htmlFor="migration-reauth-endpoint">{t('dashboard.reauthenticateEndpoint')}</label>
                      <select
                        id="migration-reauth-endpoint"
                        value={reauthRole}
                        onChange={(event) => setReauthRole(event.target.value as 'source' | 'target' | '')}
                        disabled={controlLoading !== null}
                        className="ui-input px-2 py-1 text-xs disabled:opacity-50"
                      >
                        <option value="">{t('dashboard.reauthenticateEndpointPlaceholder')}</option>
                        {oauthReauthRoles.map((role) => (
                          <option key={role} value={role}>
                            {role === 'source'
                              ? t('dashboard.reauthenticateSourceEndpoint', { provider: data.source_provider })
                              : t('dashboard.reauthenticateTargetEndpoint', { provider: data.target_provider })}
                          </option>
                        ))}
                      </select>
                    </div>
                  )}
                  <Button
                    variant="primary"
                    size="sm"
                    loading={controlLoading === 'retry'}
                    disabled={controlLoading !== null || !selectedReauthRole}
                    onClick={() => {
                      if (selectedReauthRole) void handleRetryFailed(selectedReauthRole);
                    }}
                  >
                    {controlLoading === 'retry' && `${t('common.loading')} `}
                    {t('settings.connections.reauthenticate')}
                  </Button>
                </>
              ) : (
                <Button
                  variant="primary"
                  size="sm"
                  loading={controlLoading === 'retry'}
                  disabled={controlLoading !== null}
                  onClick={() => void handleRetryFailed()}
                >
                  {controlLoading === 'retry' && `${t('common.loading')} `}
                  {t('dashboard.retryFailed')}
                </Button>
              ))}
            </>
          } />

        <div className="flex flex-wrap items-center gap-2.5">
          <StatusBadge status={data.status} />
          <Badge variant="muted" label={t('sync.oneWay')} />
          {canPerform(data, 'catch_up') && data.catch_up_available_until && (
            <span className="text-xs text-[var(--color-text-secondary)]">
              {t('dashboard.catchUpAvailableUntil', { date: formatDate(data.catch_up_available_until) })}
            </span>
          )}
        </div>

        {data.status === 'WAITING_RATE_LIMIT' && (
          <Banner
            status="warning"
            title={t('dashboard.waitingRateLimitTitle')}
            description={
              data.resume_after
                ? t('dashboard.waitingRateLimitNextAttempt', { time: formatDateTime(data.resume_after) })
                : t('dashboard.waitingRateLimitAutoResume')
            }
          />
        )}

        {/* Live Transfer Progress (rendered when RUNNING, INDEXING, or VERIFYING) */}
        {(data.status === 'RUNNING' || data.status === 'INDEXING' || data.status === 'VERIFYING') && (
          <TransferProgress
            progress={data.status === 'VERIFYING'
              ? (Math.max(0, data.total_files - data.skipped_files) > 0
                  ? Math.min(100, Math.round(((data.verified_files || 0) / Math.max(1, data.total_files - data.skipped_files)) * 100))
                  : 0)
              : byteProgressPercent}
            rate={data.status === 'VERIFYING' ? undefined : `${formatBytes(speed)}/s`}
            transferred={data.status === 'VERIFYING'
              ? `${data.verified_files || 0} / ${Math.max(0, data.total_files - data.skipped_files)}`
              : `${formatBytes(effectiveBytesDisplay)} / ${formatBytes(data.total_bytes)}`}
            remaining={data.status === 'VERIFYING' ? undefined : eta}
            labels={{
              progress: data.status === 'VERIFYING' ? t('dashboard.verifyingChecksums') : t('dashboard.progress'),
              transferRate: t('dashboard.transferRate'),
              transferred: data.status === 'VERIFYING' ? t('dashboard.verifiedFiles') : t('dashboard.transferred'),
              remaining: t('dashboard.remaining'),
            }}
          />
        )}

        <TransferEndpoints sourceLabel={t('migrations.source')} targetLabel={t('migrations.target')} oauthLabel={t('migrations.oauth')} sourceProvider={data.source_provider} sourceUrl={data.source_url} selectedPaths={data.selected_paths} targetProvider={data.target_provider} targetUrl={data.target_url} targetDir={data.target_dir} />

        {/* Active Transfers & Status / Summary 2-Column Grid */}
        <div className="grid grid-cols-1 gap-6 pt-2 md:grid-cols-2">
          <ActiveTransfersPanel title={t('dashboard.activeTransfers', { count: data.active_files?.length || 0, threads })} activeFiles={data.active_files} runningLabel={t('dashboard.running')} emptyLabel={t('dashboard.noActiveTransfers')} />
          <TransferStatusPanel title={`${t('migrations.status')} & ${t('dashboard.progress')}`}>
            <div className="space-y-2 font-sans text-xs text-[var(--color-text-muted)]">
              {data.status === 'VERIFYING' && (
                <div className="flex justify-between items-center py-1.5 border-b border-[var(--color-border-light)]">
                  <span>{t('dashboard.verifiedFiles')}:</span>
                  <span className="font-bold text-[var(--color-text-primary)]">
                    {data.verified_files || 0} / {Math.max(0, data.total_files - data.skipped_files)}
                  </span>
                </div>
              )}
              {data.resource_stats ? (
                <>
                  {renderResourceSection(t('dashboard.files'), data.resource_stats.files, t)}
                  {renderResourceSection(t('dashboard.calendars'), data.resource_stats.calendars, t)}
                  {renderResourceSection(t('dashboard.contacts'), data.resource_stats.contacts, t)}
                  {renderResourceSection(t('dashboard.mails'), data.resource_stats.mails, t)}
                </>
              ) : (
                <>
                  <div className="flex justify-between items-center py-1.5 border-b border-[var(--color-border-light)]">
                    <span>{t('dashboard.filesTotal')}</span>
                    <span className="font-bold text-[var(--color-text-primary)]">{data.total_files}</span>
                  </div>
                  <div className="flex justify-between items-center py-1.5 border-b border-[var(--color-border-light)]">
                    <span>{t('dashboard.success')}:</span>
                    <span className="font-bold text-[var(--color-success-text)]">{successFiles}</span>
                  </div>
                  <div className="flex justify-between items-center py-1.5 border-b border-[var(--color-border-light)]">
                    <span>{t('dashboard.skipped')}:</span>
                    <span className="font-bold text-[var(--color-text-primary)]">{data.skipped_files}</span>
                  </div>
                  <div className="flex justify-between items-center py-1.5">
                    <span>{t('dashboard.failed')}:</span>
                    <span className={`font-bold ${data.failed_files > 0 ? 'text-[var(--color-error-text)]' : 'text-[var(--color-text-muted)]'}`}>
                      {data.failed_files}
                    </span>
                  </div>
                </>
              )}
            </div>
          </TransferStatusPanel>
        </div>

        {/* Performance Controls Grid: Bandwidth Limit & Threads side by side */}
        <div className="grid grid-cols-1 md:grid-cols-2 gap-6 pt-2">
          {/* Bandwidth Limit Box */}
          <Card padding={5}>
            <div className="space-y-4">
              <div className="flex items-center gap-2 border-b border-[var(--color-border)] pb-2.5">
                <SignalIcon className="h-4 w-4 text-[var(--color-text-secondary)]" aria-hidden="true" />
                <h3 className="font-display font-semibold text-xs text-[var(--color-text-primary)] uppercase tracking-wider">
                  {t('dashboard.bandwidthLimit')}
                </h3>
              </div>

              <Card variant="muted" padding={3}>
                <div className="space-y-2">
                  <div className="flex items-center justify-between">
                    <label htmlFor="migration-bandwidth-limit" className="text-xs font-semibold text-[var(--color-text-secondary)]">
                      {t('dashboard.bandwidthLimit')}
                    </label>
                    <span className="text-xs font-semibold text-[var(--color-text-primary)]">
                      {getBandwidthLabel(bandwidthLimit, t('dashboard.unlimited'))}
                    </span>
                  </div>
                  <input
                    id="migration-bandwidth-limit"
                    type="range"
                    min={0}
                    max={BANDWIDTH_OPTIONS.length - 1}
                    step={1}
                    value={valueToBandwidthIndex(bandwidthLimit)}
                    disabled={bandwidthLoading}
                    onChange={(e) => setBandwidthLimit(bandwidthIndexToValue(Number(e.target.value)))}
                    {...bandwidthHandlers}
                    className="w-full cursor-pointer accent-[var(--color-text-primary)]"
                  />
                  <p className="text-xs text-[var(--color-text-secondary)] leading-relaxed">
                    {bandwidthLimit === 0 ? (
                      t('fileBrowser.bandwidthUnlimited')
                    ) : (
                      t('fileBrowser.bandwidthHint', { limit: getBandwidthLabel(bandwidthLimit, t('dashboard.unlimited')) })
                    )}
                  </p>
                </div>
              </Card>
            </div>
          </Card>

          {/* Threads / Simultaneous Transfers Box */}
          <Card padding={5}>
            <div className="space-y-4">
              <div className="flex items-center gap-2 border-b border-[var(--color-border)] pb-2.5">
                <QueueListIcon className="h-4 w-4 text-[var(--color-text-secondary)]" aria-hidden="true" />
                <h3 className="font-display font-semibold text-xs text-[var(--color-text-primary)] uppercase tracking-wider">
                  {t('dashboard.threads')}
                </h3>
              </div>

              <Card variant="muted" padding={3}>
                <div className="space-y-2">
                  <div className="flex items-center justify-between">
                    <label htmlFor="migration-threads" className="text-xs font-semibold text-[var(--color-text-secondary)]">
                      {t('dashboard.threads')}
                    </label>
                    <span className="text-xs font-semibold text-[var(--color-text-primary)]">{threads}</span>
                  </div>
                  <input
                    id="migration-threads"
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
            </div>
          </Card>
        </div>

        {data.mail_folder_report && data.mail_folder_report.length > 0 && (
          <Card padding={5}>
            <div className="space-y-3">
              <div className="flex flex-wrap items-center justify-between gap-2 border-b border-[var(--color-border)] pb-2.5">
                <h3 className="font-display font-semibold text-xs text-[var(--color-text-primary)] uppercase tracking-wider">
                  {t('dashboard.mailFolderReport')}
                </h3>
                <Button variant="secondary" size="sm" onClick={handleDownloadReport}>
                  {t('dashboard.mailFolderReportDownload')}
                </Button>
              </div>
              <div className="overflow-x-auto">
                <table className="w-full text-left font-sans text-xs">
                  <thead>
                    <tr className="border-b border-[var(--color-border)] text-[var(--color-text-secondary)]">
                      <th scope="col" className="py-2 pr-4 font-semibold">{t('dashboard.mailFolderReportFolder')}</th>
                      <th scope="col" className="py-2 px-2 text-right font-semibold">{t('dashboard.mailFolderReportFound')}</th>
                      <th scope="col" className="py-2 px-2 text-right font-semibold">{t('dashboard.mailFolderReportTransferred')}</th>
                      <th scope="col" className="py-2 px-2 text-right font-semibold">{t('dashboard.mailFolderReportSkipped')}</th>
                      <th scope="col" className="py-2 pl-2 text-right font-semibold">{t('dashboard.mailFolderReportFailed')}</th>
                    </tr>
                  </thead>
                  <tbody>
                    {data.mail_folder_report.map((row) => (
                      <tr key={row.folder} className="border-b border-[var(--color-border-light)] last:border-b-0">
                        <td className="py-2 pr-4 font-mono text-[var(--color-text-primary)]">{row.folder}</td>
                        <td className="py-2 px-2 text-right text-[var(--color-text-primary)]">{formatNumber(row.found)}</td>
                        <td className="py-2 px-2 text-right font-semibold text-[var(--color-success-text)]">{formatNumber(row.transferred)}</td>
                        <td className="py-2 px-2 text-right text-[var(--color-text-secondary)]">{formatNumber(row.skipped)}</td>
                        <td className={`py-2 pl-2 text-right font-semibold ${row.failed > 0 ? 'text-[var(--color-error-text)]' : 'text-[var(--color-text-muted)]'}`}>
                          {formatNumber(row.failed)}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </div>
          </Card>
        )}

        <ErrorOverview
          endpoint={migrationErrorsUrl({ migrationId })}
          refreshKey={`${data.failed_files}-${data.status}`}
          onDownloadReport={data.failed_files > 0 ? handleDownloadReport : undefined}
        />

        {data.error_message.trim() !== '' && (
          <div role="alert">
            <Banner status="error" title={translateStoredError(data.error_message)} />
          </div>
        )}
        </div>
      </Card>
    </div>
  );
};
