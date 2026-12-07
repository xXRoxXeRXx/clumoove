import { useState, useRef } from 'react';
import type React from 'react';
import type { User } from '../types';
import { useTranslation } from 'react-i18next';
import { useFormat } from '../utils/format';
import { LoadingIndicator } from './LoadingIndicator';
import { useTransferOverview } from '../hooks/useTransferOverview';
import {
  ArrowPathIcon,
  ArrowsRightLeftIcon,
  CircleStackIcon,
  FolderIcon,
} from './icons';
import { isActiveBackupStatus } from '../utils/backupPresentation';
import { MigrationsTab } from './migrationsDashboard/MigrationsTab';
import { SyncTab } from './migrationsDashboard/SyncTab';
import { BackupTab } from './migrationsDashboard/BackupTab';

interface MigrationsDashboardProps {
  apiUrl: string;
  token: string;
  user: User | null;
  onStartNewMigration: () => void;
  onSelectActiveMigration: (id: string) => void;
  onSelectActiveSync?: (id: string) => void;
  onSelectActiveBackup?: (id: string) => void;
  onOpenFileManager?: (profileId: string, path: string) => void;
  onOpenFilemanagerRoot?: () => void;
}

type DashboardTab = 'migrations' | 'sync' | 'backup' | 'fileManager';

export function MigrationsDashboard({
  apiUrl,
  token,
  user,
  onStartNewMigration,
  onSelectActiveMigration,
  onSelectActiveSync,
  onSelectActiveBackup,
  onOpenFileManager,
  onOpenFilemanagerRoot,
}: MigrationsDashboardProps) {
  const [activeTab, setActiveTab] = useState<DashboardTab>('migrations');
  const [searchTerm, setSearchTerm] = useState<string>('');
  const [statusFilter, setStatusFilter] = useState<string>('all');
  const tabRefs = useRef<Record<DashboardTab, HTMLButtonElement | null>>({
    migrations: null,
    sync: null,
    backup: null,
    fileManager: null,
  });
  const { t } = useTranslation();
  const { formatBytes, formatPercent } = useFormat();
  const { migrations: migrationOverview, syncJobs: syncOverview, backups: backupOverview } = useTransferOverview({ apiUrl, token, backupActive: activeTab === 'backup' });
  const {
    items: migrations, loading, error, remove: removeMigration,
    removeMany: removeMigrations, setStatus: setMigrationStatus,
  } = migrationOverview;
  const {
    items: syncJobs, loading: syncLoading, error: syncError, remove: removeSyncJob,
    removeMany: removeSyncJobs, setStatus: setSyncJobStatus,
  } = syncOverview;
  const {
    items: backupJobs, loading: backupLoading, error: backupError,
    setStatus: setBackupJobStatus,
  } = backupOverview;

  const totalTransfers = migrations.length + syncJobs.length + backupJobs.length;
  const initialDataLoading = loading || syncLoading || backupLoading;

  const activeMigrations = migrations.filter((m) => m.status === 'RUNNING' || m.status === 'INDEXING' || m.status === 'VERIFYING').length;
  const activeSyncs = syncJobs.filter((s) => s.status === 'RUNNING' || s.status === 'INDEXING' || s.status === 'VERIFYING').length;
  const activeBackups = backupJobs.filter((job) => isActiveBackupStatus(job.status)).length;
  const activeTotal = activeMigrations + activeSyncs + activeBackups;

  const completedMigrations = migrations.filter((m) => m.status === 'COMPLETED' || m.status === 'COMPLETED_WITH_ERRORS').length;
  const failedMigrations = migrations.filter((m) => m.status === 'FAILED' || m.status === 'CANCELLED').length;

  const completedSyncs = syncJobs.filter((s) => s.status === 'COMPLETED' || (s.status === 'IDLE' && s.last_run_status !== 'FAILED')).length;
  const failedSyncs = syncJobs.filter((s) => s.status === 'FAILED' || (s.status === 'IDLE' && s.last_run_status === 'FAILED')).length;

  const totalCompleted = completedMigrations + completedSyncs;
  const totalFailed = failedMigrations + failedSyncs;

  const successRate = (totalCompleted + totalFailed) > 0
    ? Math.round((totalCompleted / (totalCompleted + totalFailed)) * 100)
    : 100;

  const totalBytesMigrated = migrations.reduce((acc, m) => acc + (m.processed_bytes || 0), 0)
    + syncJobs.reduce((acc, s) => acc + (s.processed_bytes || 0), 0)
    + backupJobs.reduce((acc, job) => acc + (job.processed_bytes || 0), 0);

  // The shared Tabs component cannot yet preserve this tablist's count badges and adjacent filters.
  // Keep its horizontal keyboard contract in sync when those extension points are added.
  function selectTab(tab: DashboardTab): void {
    if (tab === 'fileManager') {
      onOpenFilemanagerRoot?.();
      return;
    }
    setActiveTab(tab);
    tabRefs.current[tab]?.focus();
  }

  function handleTabKeyDown(event: React.KeyboardEvent<HTMLButtonElement>, tab: DashboardTab): void {
    let nextTab: DashboardTab;

    switch (event.key) {
      case 'ArrowRight':
        nextTab = tab === 'migrations' ? 'sync' : tab === 'sync' ? 'backup' : tab === 'backup' ? 'fileManager' : 'migrations';
        break;
      case 'ArrowLeft':
        nextTab = tab === 'migrations' ? 'fileManager' : tab === 'sync' ? 'migrations' : tab === 'backup' ? 'sync' : 'backup';
        break;
      case 'Home':
        nextTab = 'migrations';
        break;
      case 'End':
        nextTab = 'fileManager';
        break;
      default:
        return;
    }

    event.preventDefault();
    selectTab(nextTab);
  }

  const dashboardTabs = [
    {
      key: 'migrations' as const,
      id: 'migrations-tab',
      icon: ArrowsRightLeftIcon,
      label: t('sync.tabMigrations'),
      count: migrations.length,
      panelId: 'migrations-panel',
    },
    {
      key: 'sync' as const,
      id: 'sync-tab',
      icon: ArrowPathIcon,
      label: t('sync.tabSyncs'),
      count: syncJobs.length,
      panelId: 'sync-panel',
    },
    {
      key: 'backup' as const,
      id: 'backup-tab',
      icon: CircleStackIcon,
      label: t('backup.tab'),
      count: backupJobs.length,
      panelId: 'backup-panel',
    },
    {
      key: 'fileManager' as const,
      id: 'filemanager-tab',
      icon: FolderIcon,
      label: t('sync.tabFileManager'),
      panelId: undefined,
      count: undefined,
    },
  ];

  return (
    <div className="w-full space-y-6">
      {/* Welcome Banner */}
      <section className="ui-section-elevated p-6">
        <div className="flex flex-col items-start justify-between gap-6 md:flex-row md:items-center">
          <div className="space-y-2">
            <p className="text-xs font-medium text-[var(--color-text-muted)]">{t('migrations.tagline')}</p>
            <h1 className="font-display text-2xl font-semibold tracking-tight text-[var(--color-text-primary)]">
              {t('migrations.welcome', { name: user?.display_name || t('common.user') })}
            </h1>
            <p className="max-w-xl text-sm text-[var(--color-text-secondary)]">
              {t('migrations.welcomeSub')}
            </p>
          </div>
          <div className="shrink-0">
            <button
              onClick={onStartNewMigration}
              className="ui-button-primary px-4 py-2 text-sm font-medium"
            >
              {t('migrations.newMigration')}
            </button>
          </div>
        </div>
      </section>

      {initialDataLoading ? (
        <div className="flex flex-col items-center justify-center py-20 gap-4" aria-live="polite">
          <LoadingIndicator label={t('migrations.loadingData')} />
        </div>
      ) : (
        <>
          {/* Stats Widgets Grid */}
          <div className="grid grid-cols-2 lg:grid-cols-4 gap-4">
            <div className="ui-card p-4 flex items-center gap-4">
              <div className="flex flex-col text-left">
                <span className="text-[10px] font-mono text-[var(--color-text-muted)] uppercase tracking-wider">{t('migrations.dataTransferred')}</span>
                <span className="font-display font-extrabold text-lg text-[var(--color-text-primary)] leading-tight mt-0.5">
                  {formatBytes(totalBytesMigrated)}
                </span>
              </div>
            </div>

            <div className="ui-card p-4 flex items-center gap-4">
              <div className="flex flex-col text-left">
                <span className="text-[10px] font-mono text-[var(--color-text-muted)] uppercase tracking-wider">{t('migrations.migrations')}</span>
                <span className="font-display font-extrabold text-lg text-[var(--color-text-primary)] leading-tight mt-0.5">
                  {totalTransfers}
                </span>
              </div>
            </div>

            <div className="ui-card p-4 flex items-center gap-4">
              <div className="flex flex-col text-left">
                <span className="text-[10px] font-mono text-[var(--color-text-muted)] uppercase tracking-wider">{t('migrations.active')}</span>
                <span className="font-display font-extrabold text-lg text-[var(--color-text-primary)] leading-tight mt-0.5">
                  {activeTotal}
                </span>
              </div>
            </div>

            <div className="ui-card p-4 flex items-center gap-4">
              <div className="flex flex-col text-left">
                <span className="text-[10px] font-mono text-[var(--color-text-muted)] uppercase tracking-wider">{t('migrations.successRate')}</span>
                <span className="font-display font-extrabold text-lg text-[var(--color-text-primary)] leading-tight mt-0.5">
                  {formatPercent(successRate)}
                </span>
              </div>
            </div>
          </div>

          {/* Navigation Tabs */}
          <div
            className="flex flex-wrap items-center gap-2"
            role="tablist"
            aria-label={t('migrations.title')}
          >
            {dashboardTabs.map((item) => {
              const isSelected = activeTab === item.key;
              return (
                <button
                  key={item.key}
                  ref={(node) => { tabRefs.current[item.key] = node; }}
                  id={item.id}
                  onClick={() => selectTab(item.key)}
                  role="tab"
                  aria-selected={item.key === 'fileManager' ? false : isSelected}
                  aria-controls={item.panelId}
                  tabIndex={item.key === 'fileManager' ? -1 : (isSelected ? 0 : -1)}
                  onKeyDown={(event) => handleTabKeyDown(event, item.key)}
                  className={`flex items-center gap-2 px-4 py-2 border font-medium text-sm transition-colors ${
                    isSelected && item.key !== 'fileManager'
                      ? 'ui-button-primary border-[var(--color-bg-inverse)]'
                      : 'ui-button-secondary hover:bg-[var(--color-bg-tertiary)]'
                  }`}
                >
                  <item.icon className="w-4 h-4 shrink-0" aria-hidden="true" />
                  <span>{item.label}</span>
                  {typeof item.count === 'number' && (
                    <span
                      className={`shrink-0 px-2 py-0.5 text-[10px] font-mono rounded-full ${
                        isSelected && item.key !== 'fileManager'
                          ? 'bg-[var(--color-bg-primary)] text-[var(--color-text-primary)]'
                          : 'bg-[var(--color-bg-tertiary)] text-[var(--color-text-muted)]'
                      }`}
                    >
                      {item.count}
                    </span>
                  )}
                </button>
              );
            })}
          </div>

          {/* Main Section with Search Filter Bar & Tab Content */}
          <div className="ui-card min-h-[560px] space-y-6 p-4 sm:p-6">
            <div className="flex flex-col sm:flex-row items-stretch sm:items-center justify-between pb-4 border-b border-[var(--color-border)]/60 gap-4">
              <div className="flex items-center gap-2">
                <h2 className="font-display font-semibold text-base text-[var(--color-text-primary)]">
                  {activeTab === 'sync' ? t('sync.tabSyncs') : activeTab === 'backup' ? t('backup.tab') : t('sync.tabMigrations')}
                </h2>
              </div>

              <div className="flex items-center gap-2.5 w-full sm:w-auto">
                <div className="relative flex-1 sm:w-64">
                  <input
                    type="text"
                    value={searchTerm}
                    onChange={(e) => setSearchTerm(e.target.value)}
                    placeholder={t('migrations.searchPlaceholder')}
                    aria-label={t('migrations.searchLabel')}
                    className="ui-input h-9 w-full px-3 text-sm text-[var(--color-text-primary)]"
                  />
                </div>

                <select
                  value={statusFilter}
                  onChange={(e) => setStatusFilter(e.target.value)}
                  aria-label={t('migrations.statusFilterLabel')}
                  className="ui-input h-9 cursor-pointer px-3 text-xs font-mono text-[var(--color-text-secondary)]"
                >
                  <option value="all">{t('migrations.filterAll')}</option>
                  <option value="active">{t('migrations.filterActive')}</option>
                  <option value="completed">{t('migrations.filterCompleted')}</option>
                  <option value="failed">{t('migrations.filterFailed')}</option>
                  <option value="paused">{t('migrations.filterPaused')}</option>
                </select>
              </div>
            </div>

            <div
              id={activeTab === 'sync' ? 'sync-panel' : activeTab === 'backup' ? 'backup-panel' : 'migrations-panel'}
              role="tabpanel"
              aria-labelledby={activeTab === 'sync' ? 'sync-tab' : activeTab === 'backup' ? 'backup-tab' : 'migrations-tab'}
              className="min-h-[360px]"
            >
              {activeTab === 'sync' ? (
                <SyncTab
                  syncJobs={syncJobs}
                  searchTerm={searchTerm}
                  statusFilter={statusFilter}
                  loading={syncLoading}
                  error={syncError}
                  removeSyncJob={removeSyncJob}
                  removeSyncJobs={removeSyncJobs}
                  setSyncJobStatus={setSyncJobStatus}
                  onSelectActiveSync={onSelectActiveSync}
                  onStartNewSync={onStartNewMigration}
                  onOpenFileManager={onOpenFileManager}
                />
              ) : activeTab === 'backup' ? (
                <BackupTab
                  backupJobs={backupJobs}
                  loading={backupLoading}
                  error={backupError}
                  setBackupJobStatus={setBackupJobStatus}
                  onSelectActiveBackup={onSelectActiveBackup}
                  onOpenFileManager={onOpenFileManager}
                />
              ) : (
                <MigrationsTab
                  migrations={migrations}
                  searchTerm={searchTerm}
                  statusFilter={statusFilter}
                  loading={loading}
                  error={error}
                  removeMigration={removeMigration}
                  removeMigrations={removeMigrations}
                  setMigrationStatus={setMigrationStatus}
                  onStartNewMigration={onStartNewMigration}
                  onSelectActiveMigration={onSelectActiveMigration}
                  onOpenFileManager={onOpenFileManager}
                />
              )}
            </div>
          </div>
        </>
      )}
    </div>
  );
}
