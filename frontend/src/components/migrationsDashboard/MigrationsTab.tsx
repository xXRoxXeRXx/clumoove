import { useState, useCallback } from 'react';
import type React from 'react';
import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';
import { EmptyState } from '@astryxdesign/core/EmptyState';
import { isMailProvider, type Migration } from '../../types';
import { useFormat } from '../../utils/format';
import { useApiError } from '../../utils/apiError';
import { useConfirm } from '../../contexts/useConfirm';
import { useToast } from '../../contexts/useToast';
import { apiErrorMessage } from '../../utils/apiClient';
import { controlMigration, deleteMigration, startMigrationCatchUp } from '../../api/migrations';
import { canPerform, pauseResumeAction } from '../../utils/jobActions';
import { Button } from '../Button';
import { StatusBadge } from '../StatusBadge';
import { LoadingIndicator } from '../LoadingIndicator';
import { ProgressBar } from '../ProgressBar';
import {
  ArrowPathIcon,
  CalendarDaysIcon,
  CloudArrowDownIcon,
  CloudArrowUpIcon,
  EnvelopeIcon,
  TrashIcon,
} from '../icons';
import { commonParentPath } from './paths';
import { PauseResumeIconButton } from './shared';

export interface MigrationsTabProps {
  migrations: Migration[];
  searchTerm: string;
  statusFilter: string;
  loading: boolean;
  error: string;
  removeMigration: (id: string) => void;
  removeMigrations: (ids: Iterable<string>) => void;
  setMigrationStatus: (id: string, status: Migration['status']) => void;
  onStartNewMigration: () => void;
  onSelectActiveMigration: (id: string) => void;
  onOpenFileManager?: (profileId: string, path: string) => void;
}

const isDeletableMigration = (status: string) =>
  !['RUNNING', 'INDEXING', 'VERIFYING', 'SCHEDULED', 'PENDING', 'WAITING_RATE_LIMIT'].includes(status);

export function MigrationsTab({
  migrations,
  searchTerm,
  statusFilter,
  loading,
  error,
  removeMigration,
  removeMigrations,
  setMigrationStatus,
  onStartNewMigration,
  onSelectActiveMigration,
  onOpenFileManager,
}: MigrationsTabProps) {
  const [deleteLoading, setDeleteLoading] = useState<string | null>(null);
  const [deleteAllLoading, setDeleteAllLoading] = useState<boolean>(false);
  const [controlLoading, setControlLoading] = useState<string | null>(null);

  const { t } = useTranslation();
  const { formatBytes, formatDate, formatDateTime } = useFormat();
  const translateApiError = useApiError();
  const confirm = useConfirm();
  const toast = useToast();

  const matchesMigrationFilter = useCallback((m: Migration) => {
    const matchSearch = !searchTerm || [m.id, m.source_provider, m.target_provider, m.source_url, m.target_url]
      .some((val) => val && String(val).toLowerCase().includes(searchTerm.toLowerCase()));
    if (!matchSearch) return false;

    if (statusFilter === 'active') return m.status === 'RUNNING' || m.status === 'INDEXING' || m.status === 'VERIFYING' || m.status === 'WAITING_RATE_LIMIT';
    if (statusFilter === 'completed') return m.status === 'COMPLETED' || m.status === 'COMPLETED_WITH_ERRORS';
    if (statusFilter === 'failed') return m.status === 'FAILED' || m.status === 'CANCELLED';
    if (statusFilter === 'paused') return m.status === 'PAUSED' || m.status === 'PAUSED_CONNECTION_LOSS' || m.status === 'WAITING_RATE_LIMIT';
    return true;
  }, [searchTerm, statusFilter]);

  const filteredMigrations = migrations.filter(matchesMigrationFilter);
  const deletableMigrations = filteredMigrations.filter((m) => isDeletableMigration(m.status));

  const handleDelete = async (id: string, e: React.MouseEvent) => {
    e.stopPropagation();

    const ok = await confirm({ message: t('migrations.deleteConfirm') });
    if (!ok) return;

    setDeleteLoading(id);
    try {
      const result = await deleteMigration({ migrationId: id });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('migrations.deleteFailed')));
      removeMigration(id);
    } catch (err: unknown) {
      toast(err instanceof Error ? err.message : t('migrations.deleteError'), 'error');
    } finally {
      setDeleteLoading(null);
    }
  };

  const handleDeleteAllMigrations = async () => {
    const ids = deletableMigrations.map((m) => m.id);
    if (ids.length === 0) return;

    const ok = await confirm({
      message: t('migrations.deleteAllConfirm', { count: ids.length }),
      confirmLabel: t('migrations.deleteAll'),
    });
    if (!ok) return;

    setDeleteAllLoading(true);
    let failCount = 0;
    let firstErrorCode: string | null = null;
    const successIds = new Set<string>();

    for (const id of ids) {
      try {
        const result = await deleteMigration({ migrationId: id });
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
      removeMigrations(successIds);
    }

    if (failCount > 0) {
      toast(firstErrorCode ? translateApiError(firstErrorCode) : t('migrations.deleteError'), 'error');
    }

    setDeleteAllLoading(false);
  };

  const handleMigrationControl = async (migration: Migration, e: React.MouseEvent) => {
    e.stopPropagation();
    const action = pauseResumeAction(migration);
    if (!action) return;
    setControlLoading(migration.id);
    try {
      const result = await controlMigration({ migrationId: migration.id, action });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('dashboard.actionFailedMsg', { action })));
      setMigrationStatus(migration.id, action === 'pause' ? 'PAUSED' : 'RUNNING');
    } catch (err) {
      toast(err instanceof Error ? err.message : t('dashboard.actionFailedMsg', { action }), 'error');
    } finally {
      setControlLoading(null);
    }
  };

  const handleCatchUp = async (migration: Migration, e: React.MouseEvent) => {
    e.stopPropagation();
    if (!canPerform(migration, 'catch_up')) return;
    setControlLoading(migration.id);
    try {
      const result = await startMigrationCatchUp({ migrationId: migration.id });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('dashboard.catchUpFailed')));
      setMigrationStatus(migration.id, 'INDEXING');
      toast(t('dashboard.catchUpStarted'), 'info');
    } catch (err) {
      toast(err instanceof Error ? err.message : t('dashboard.catchUpFailed'), 'error');
    } finally {
      setControlLoading(null);
    }
  };

  if (loading) {
    return (
      <div className="flex flex-col items-center justify-center py-20 gap-4">
        <LoadingIndicator label={t('migrations.loadingData')} />
      </div>
    );
  }

  if (error) {
    return (
      <div role="alert">
        <Banner status="error" title={error} />
      </div>
    );
  }

  if (filteredMigrations.length === 0) {
    return (
      <div className="py-12">
        <EmptyState
          title={t('migrations.noMigrations')}
          description={t('migrations.noMigrationsSub')}
          actions={
            <Button variant="primary" onClick={onStartNewMigration}>
              {t('migrations.startFirst')}
            </Button>
          }
        />
      </div>
    );
  }

  return (
    <div className="overflow-x-auto">
      <table className="ui-responsive-table w-full text-left border-collapse">
        <thead>
          <tr className="border-b border-[var(--color-border)]/60 text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-wider">
            <th className="py-4.5 px-4 font-semibold">{t('migrations.createdAt')}</th>
            <th className="py-4.5 px-4 font-semibold">{t('migrations.sourceTarget')}</th>
            <th className="py-4.5 px-4 font-semibold">{t('migrations.status')}</th>
            <th className="py-4.5 px-4 font-semibold">{t('migrations.progress')}</th>
            <th className="py-4.5 px-4 font-semibold text-right">{t('migrations.actions')}</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-[var(--color-border-light)]">
          {filteredMigrations.map((mig) => {
            const createdDate = formatDateTime(mig.created_at);
            const verifiableFiles = Math.max(0, mig.total_files - (mig.skipped_files || 0));
            const isVerifying = mig.status === 'VERIFYING';
            const valueText = isVerifying
              ? t('migrations.verifyingCount', { verified: mig.verified_files || 0, total: verifiableFiles })
              : t('migrations.filesCount', { processed: mig.processed_files, total: mig.total_files });
            const progress = isVerifying
              ? (verifiableFiles > 0 ? ((mig.verified_files || 0) / verifiableFiles) * 100 : 0)
              : (mig.total_files > 0 ? (mig.processed_files / mig.total_files) * 100 : 0);

            return (
              <tr key={mig.id} className="transition-colors hover:bg-[var(--color-bg-tertiary)]">
                <td data-label={t('migrations.createdAt')} className="py-4 px-4 whitespace-nowrap">
                  <div className="flex items-center gap-2 text-xs text-[var(--color-text-secondary)]">
                    <CalendarDaysIcon className="size-4 text-[var(--color-text-muted)]" aria-hidden="true" />
                    {createdDate}
                  </div>
                </td>

                <td data-label={t('migrations.sourceTarget')} className="py-4 px-4">
                  <button type="button" onClick={() => onSelectActiveMigration(mig.id)} className="flex w-full items-center gap-2.5 text-left" aria-label={t('migrations.sourceTarget')}>
                    {(isMailProvider(mig.source_provider) || (mig.selected_mails?.length ?? 0) > 0) && (
                      <EnvelopeIcon className="size-4 text-[var(--color-text-secondary)] shrink-0" aria-label={t('migrations.mailMigration')} />
                    )}
                    <div className="flex flex-col text-left">
                      <span className="text-xs font-bold text-[var(--color-text-primary)] capitalize leading-snug">
                        {mig.source_provider}
                      </span>
                      <span className="text-[10px] text-[var(--color-text-muted)] max-w-[120px] truncate block">
                        {mig.source_url || t('migrations.oauth')}
                      </span>
                      <span
                        className="text-[10px] text-[var(--color-text-secondary)] max-w-[120px] truncate block"
                        title={(mig.selected_mails?.length ? mig.selected_mails : mig.selected_paths)?.join(', ') || '/'}
                      >
                        {t('sync.sourcePath')}: {(mig.selected_mails?.length ? mig.selected_mails : mig.selected_paths)?.length ? (mig.selected_mails?.length ? mig.selected_mails : mig.selected_paths)?.join(', ') : '/'}
                      </span>
                    </div>

                    <span className="text-[var(--color-text-muted)]" aria-hidden="true">→</span>

                    <div className="flex flex-col text-left">
                      <span className="text-xs font-bold text-[var(--color-text-primary)] capitalize leading-snug">
                        {mig.target_provider}
                      </span>
                      <span className="text-[10px] text-[var(--color-text-muted)] max-w-[120px] truncate block">
                        {mig.target_url || t('migrations.oauth')}
                      </span>
                      <span className="text-[10px] text-[var(--color-text-secondary)] max-w-[120px] truncate block" title={mig.target_dir || '/'}>
                        {t('sync.targetPath')}: {mig.target_dir || '/'}
                      </span>
                    </div>
                  </button>
                </td>

                <td data-label={t('migrations.status')} className="py-4 px-4 whitespace-nowrap">
                  <div className="flex flex-col gap-1 items-start">
                    <StatusBadge status={mig.status} size="sm" />
                    {mig.status === 'WAITING_RATE_LIMIT' && mig.resume_after && (
                      <span className="text-[10px] text-[var(--color-text-muted)]">
                        {t('migrations.nextAttempt', { time: formatDateTime(mig.resume_after) })}
                      </span>
                    )}
                    {canPerform(mig, 'catch_up') && mig.catch_up_available_until && (
                      <span className="text-[10px] text-[var(--color-text-muted)]">
                        {t('dashboard.catchUpAvailableUntil', { date: formatDate(mig.catch_up_available_until) })}
                      </span>
                    )}
                  </div>
                </td>

                <td data-label={t('migrations.progress')} className="py-4 px-4">
                  <div className="flex flex-col gap-1.5 min-w-[120px]">
                    <div className="flex items-center justify-between text-[10px] text-[var(--color-text-muted)]">
                      <span>{valueText}</span>
                      {!isVerifying && mig.total_bytes > 0 && (
                        <span>{formatBytes(mig.processed_bytes)}</span>
                      )}
                    </div>
                    <ProgressBar
                      label={t('migrations.progress')}
                      valueText={valueText}
                      className="h-1.5"
                      value={progress}
                      indicatorClassName={
                        mig.status === 'FAILED'
                          ? 'ui-progress-error'
                          : mig.status === 'COMPLETED_WITH_ERRORS'
                            ? 'ui-progress-warning'
                            : mig.status === 'COMPLETED'
                              ? 'ui-progress-success'
                              : 'bg-[var(--color-bg-inverse)]'
                      }
                    />
                  </div>
                </td>

                <td data-label={t('migrations.actions')} className="py-4 px-4 text-right whitespace-nowrap">
                  <div className="flex justify-end items-center gap-2">
                    {canPerform(mig, 'catch_up') && (
                      <Button
                        variant="icon"
                        size="sm"
                        onClick={(e) => void handleCatchUp(mig, e)}
                        disabled={controlLoading === mig.id}
                        ariaLabel={t('dashboard.catchUp')}
                      >
                        <ArrowPathIcon className={`size-4 ${controlLoading === mig.id ? 'animate-spin' : ''}`} aria-hidden="true" />
                      </Button>
                    )}
                    <PauseResumeIconButton
                      toggleAction={pauseResumeAction(mig)}
                      loading={controlLoading === mig.id}
                      disabled={controlLoading === mig.id}
                      pauseLabel={t('dashboard.pause')}
                      resumeLabel={t('dashboard.resume')}
                      onClick={(e) => handleMigrationControl(mig, e)}
                    />
                    <Button
                      variant="icon"
                      size="sm"
                      onClick={(e) => handleDelete(mig.id, e)}
                      disabled={deleteLoading === mig.id || !isDeletableMigration(mig.status)}
                      className="text-[var(--color-error-text)] hover:bg-[var(--color-error-bg)]"
                      ariaLabel={t('migrations.deleteMigration')}
                    >
                      {deleteLoading === mig.id
                        ? <ArrowPathIcon className="size-4 animate-spin" aria-hidden="true" />
                        : <TrashIcon className="size-4" aria-hidden="true" />}
                    </Button>
                    {mig.source_profile_id && onOpenFileManager && (
                      <Button
                        variant="icon"
                        size="sm"
                        onClick={(event) => { event.stopPropagation(); onOpenFileManager(mig.source_profile_id!, commonParentPath(mig.selected_paths)); }}
                        ariaLabel={t('files.openSource')}
                      >
                        <CloudArrowDownIcon className="size-4" aria-hidden="true" />
                      </Button>
                    )}
                    {mig.target_profile_id && onOpenFileManager && (
                      <Button
                        variant="icon"
                        size="sm"
                        onClick={(event) => { event.stopPropagation(); onOpenFileManager(mig.target_profile_id!, mig.target_dir || '/'); }}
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
      {deletableMigrations.length > 3 && (
        <div className="p-4 flex justify-end">
          <Button
            variant="danger"
            size="sm"
            loading={deleteAllLoading}
            onClick={handleDeleteAllMigrations}
            aria-label={t('migrations.deleteAll')}
          >
            <TrashIcon className="size-4" aria-hidden="true" />
            <span>{t('migrations.deleteAll')}</span>
          </Button>
        </div>
      )}
    </div>
  );
}
