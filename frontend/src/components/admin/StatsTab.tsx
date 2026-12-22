import { useState, useEffect } from 'react';
import { useTranslation } from 'react-i18next';
import { Card } from '@astryxdesign/core/Card';
import { PresentationChartBarIcon as BarChart3 } from '../icons';
import { adminApi, type AdminStats } from '../../api/admin';
import { StatusBadge } from '../StatusBadge';
import { LoadingIndicator } from '../LoadingIndicator';
import { SectionCard } from './shared';

export function StatsTab() {
  const { t } = useTranslation();
  const [stats, setStats] = useState<AdminStats | null>(null);

  useEffect(() => {
    let cancelled = false;
    void (async () => {
      const res = await adminApi.stats();
      if (res.ok && !cancelled) setStats(res.data ?? null);
    })();
    return () => { cancelled = true; };
  }, []);

  if (!stats) return <div className="flex justify-center py-8"><LoadingIndicator label={t('common.loading')} /></div>;

  const statTile = (label: string, value: number | string) => (
    <Card variant="muted" padding={4}>
      <div className="text-2xl font-display font-semibold text-[var(--color-text-primary)]">{value}</div>
      <div className="text-xs text-[var(--color-text-secondary)] mt-1">{label}</div>
    </Card>
  );

  const totalSyncs = Object.values(stats.syncs_by_status || {}).reduce((a, b) => a + b, 0);

  return (
    <SectionCard icon={BarChart3} title={t('admin.tabs.stats')}>
      <div className="grid grid-cols-2 md:grid-cols-5 gap-3">
        {statTile(t('admin.stats.totalUsers'), stats.total_users)}
        {statTile(t('admin.stats.activeUsers'), stats.active_users)}
        {statTile(t('admin.stats.totalMigrations'), Object.values(stats.migrations_by_status).reduce((a, b) => a + b, 0))}
        {statTile(t('admin.stats.totalSyncs'), totalSyncs)}
        {statTile(t('admin.stats.totalTasks'), Object.values(stats.tasks_by_status).reduce((a, b) => a + b, 0))}
      </div>

      <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
        <Card padding={4}>
          <div className="text-xs font-semibold text-[var(--color-text-primary)] mb-3">{t('admin.stats.migrationsByStatus')}</div>
          <div className="space-y-2">
            {Object.entries(stats.migrations_by_status).map(([k, v]) => (
              <div key={k} className="flex items-center justify-between text-xs">
                <StatusBadge status={k} size="sm" />
                <span>{v}</span>
              </div>
            ))}
            {Object.keys(stats.migrations_by_status).length === 0 && <div className="text-[var(--color-text-secondary)]">—</div>}
          </div>
        </Card>
        <Card padding={4}>
          <div className="text-xs font-semibold text-[var(--color-text-primary)] mb-3">{t('admin.stats.syncsByStatus')}</div>
          <div className="space-y-2">
            {Object.entries(stats.syncs_by_status || {}).map(([k, v]) => (
              <div key={k} className="flex items-center justify-between text-xs">
                <StatusBadge status={k} size="sm" />
                <span>{v}</span>
              </div>
            ))}
            {Object.keys(stats.syncs_by_status || {}).length === 0 && <div className="text-[var(--color-text-secondary)]">—</div>}
          </div>
        </Card>
        <Card padding={4}>
          <div className="text-xs font-semibold text-[var(--color-text-primary)] mb-3">{t('admin.stats.tasksByStatus')}</div>
          <div className="space-y-2">
            {Object.entries(stats.tasks_by_status).map(([k, v]) => (
              <div key={k} className="flex items-center justify-between text-xs">
                <StatusBadge status={k} size="sm" />
                <span>{v}</span>
              </div>
            ))}
            {Object.keys(stats.tasks_by_status).length === 0 && <div className="text-[var(--color-text-secondary)]">—</div>}
          </div>
        </Card>
      </div>
    </SectionCard>
  );
}
