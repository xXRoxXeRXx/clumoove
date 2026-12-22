import { useState } from 'react';
import type { User } from '../types';
import { useTranslation } from 'react-i18next';
import { Badge } from '@astryxdesign/core/Badge';
import { Card } from '@astryxdesign/core/Card';
import { Tab, TabList } from '@astryxdesign/core/TabList';
import { useFormat } from '../utils/format';
import { Button } from './Button';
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

  function selectTab(tab: DashboardTab): void {
    if (tab === 'fileManager') {
      onOpenFilemanagerRoot?.();
      return;
    }
    setActiveTab(tab);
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
      panelId: 'filemanager-panel',
      count: undefined,
    },
  ];

  return (
    <div className="w-full space-y-6">
      {/* Welcome Banner */}
      <Card padding={6} elevation="low">
        <div className="flex flex-col items-start justify-between gap-6 md:flex-row md:items-center">
          <div className="space-y-1.5">
            <p className="text-xs font-medium text-[var(--color-text-secondary)]">{t('migrations.tagline')}</p>
            <h1 className="font-display text-2xl font-semibold tracking-tight text-[var(--color-text-primary)]">
              {t('migrations.welcome', { name: user?.display_name || t('common.user') })}
            </h1>
            <p className="max-w-xl text-sm text-[var(--color-text-secondary)]">
              {t('migrations.welcomeSub')}
            </p>
          </div>
          <div className="shrink-0">
            <Button variant="primary" onClick={onStartNewMigration}>
              {t('migrations.newMigration')}
            </Button>
          </div>
        </div>
      </Card>

      {initialDataLoading ? (
        <div className="flex flex-col items-center justify-center py-20 gap-4" aria-live="polite">
          <LoadingIndicator label={t('migrations.loadingData')} />
        </div>
      ) : (
        <>
          {/* Stats Widgets Grid */}
          <div className="grid grid-cols-2 lg:grid-cols-4 gap-4">
            <Card padding={4}>
              <div className="flex flex-col text-left">
                <span className="text-xs font-medium text-[var(--color-text-secondary)]">{t('migrations.dataTransferred')}</span>
                <span className="font-display font-semibold text-xl text-[var(--color-text-primary)] leading-tight mt-1">
                  {formatBytes(totalBytesMigrated)}
                </span>
              </div>
            </Card>

            <Card padding={4}>
              <div className="flex flex-col text-left">
                <span className="text-xs font-medium text-[var(--color-text-secondary)]">{t('migrations.migrations')}</span>
                <span className="font-display font-semibold text-xl text-[var(--color-text-primary)] leading-tight mt-1">
                  {totalTransfers}
                </span>
              </div>
            </Card>

            <Card padding={4}>
              <div className="flex flex-col text-left">
                <span className="text-xs font-medium text-[var(--color-text-secondary)]">{t('migrations.active')}</span>
                <span className="font-display font-semibold text-xl text-[var(--color-text-primary)] leading-tight mt-1">
                  {activeTotal}
                </span>
              </div>
            </Card>

            <Card padding={4}>
              <div className="flex flex-col text-left">
                <span className="text-xs font-medium text-[var(--color-text-secondary)]">{t('migrations.successRate')}</span>
                <span className="font-display font-semibold text-xl text-[var(--color-text-primary)] leading-tight mt-1">
                  {formatPercent(successRate)}
                </span>
              </div>
            </Card>
          </div>

          {/* Navigation Tabs */}
          <div
            onKeyDown={(event) => {
              const target = event.target as HTMLElement | null;
              if (!target || target.getAttribute('role') !== 'tab') return;
              const order: DashboardTab[] = ['migrations', 'sync', 'backup', 'fileManager'];
              const currentIndex = order.findIndex((key) => `${key === 'fileManager' ? 'filemanager' : key}-tab` === target.id);
              if (currentIndex === -1) return;
              let nextIndex = -1;
              if (event.key === 'ArrowRight') nextIndex = (currentIndex + 1) % order.length;
              else if (event.key === 'ArrowLeft') nextIndex = (currentIndex - 1 + order.length) % order.length;
              else if (event.key === 'Home') nextIndex = 0;
              else if (event.key === 'End') nextIndex = order.length - 1;
              if (nextIndex === -1) return;
              event.preventDefault();
              const nextTab = order[nextIndex];
              selectTab(nextTab);
              const nextId = `${nextTab === 'fileManager' ? 'filemanager' : nextTab}-tab`;
              document.getElementById(nextId)?.focus();
            }}
          >
            <TabList
              role="tablist"
              value={activeTab}
              onChange={(next) => selectTab(next as DashboardTab)}
              hasDivider
              aria-label={t('migrations.title')}
            >
              {dashboardTabs.map((item) => (
                <Tab
                  key={item.key}
                  id={item.id}
                  value={item.key}
                  label={item.label}
                  panelId={item.panelId}
                  icon={<item.icon className="w-4 h-4 shrink-0" aria-hidden="true" />}
                  endContent={
                    typeof item.count === 'number' ? (
                      <Badge variant="neutral" label={item.count} />
                    ) : undefined
                  }
                />
              ))}
            </TabList>
          </div>

          {/* Main Section with Search Filter Bar & Tab Content */}
          <Card padding={5}>
            <div className="min-h-[540px] space-y-6">
              <div className="flex flex-col sm:flex-row items-stretch sm:items-center justify-between pb-4 border-b border-[var(--color-border)] gap-4">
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
                    className="ui-input h-9 cursor-pointer px-3 text-sm text-[var(--color-text-secondary)]"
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
          </Card>
        </>
      )}
    </div>
  );
}
