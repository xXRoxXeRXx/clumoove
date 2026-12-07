import { useState, useEffect } from 'react';
import { useTranslation } from 'react-i18next';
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

  const card = (label: string, value: number | string) => (
    <div className="p-4 rounded-lg border border-[var(--color-border)] bg-[var(--color-bg-tertiary)]/40">
      <div className="text-2xl font-display font-semibold text-[var(--color-text-primary)]">{value}</div>
      <div className="text-xs uppercase tracking-wider text-[var(--color-text-muted)] mt-1">{label}</div>
    </div>
  );

  const totalSyncs = Object.values(stats.syncs_by_status || {}).reduce((a, b) => a + b, 0);

  return (
    <SectionCard icon={BarChart3} title={t('admin.tabs.stats')}>
      <div className="grid grid-cols-2 md:grid-cols-5 gap-3">
        {card(t('admin.stats.totalUsers'), stats.total_users)}
        {card(t('admin.stats.activeUsers'), stats.active_users)}
        {card(t('admin.stats.totalMigrations'), Object.values(stats.migrations_by_status).reduce((a, b) => a + b, 0))}
        {card(t('admin.stats.totalSyncs'), totalSyncs)}
        {card(t('admin.stats.totalTasks'), Object.values(stats.tasks_by_status).reduce((a, b) => a + b, 0))}
      </div>

      <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
        <div className="p-4 rounded-lg border border-[var(--color-border)]">
          <div className="text-xs font-bold text-[var(--color-text-primary)] mb-3">{t('admin.stats.migrationsByStatus')}</div>
          <div className="space-y-1.5">
            {Object.entries(stats.migrations_by_status).map(([k, v]) => (
              <div key={k} className="flex items-center justify-between text-xs">
                <StatusBadge status={k} size="sm" />
                <span className="font-mono">{v}</span>
              </div>
            ))}
            {Object.keys(stats.migrations_by_status).length === 0 && <div className="text-[var(--color-text-muted)]">—</div>}
          </div>
        </div>
        <div className="p-4 rounded-lg border border-[var(--color-border)]">
          <div className="text-xs font-bold text-[var(--color-text-primary)] mb-3">{t('admin.stats.syncsByStatus')}</div>
          <div className="space-y-1.5">
            {Object.entries(stats.syncs_by_status || {}).map(([k, v]) => (
              <div key={k} className="flex items-center justify-between text-xs">
                <StatusBadge status={k} size="sm" />
                <span className="font-mono">{v}</span>
              </div>
            ))}
            {Object.keys(stats.syncs_by_status || {}).length === 0 && <div className="text-[var(--color-text-muted)]">—</div>}
          </div>
        </div>
        <div className="p-4 rounded-lg border border-[var(--color-border)]">
          <div className="text-xs font-bold text-[var(--color-text-primary)] mb-3">{t('admin.stats.tasksByStatus')}</div>
          <div className="space-y-1.5">
            {Object.entries(stats.tasks_by_status).map(([k, v]) => (
              <div key={k} className="flex items-center justify-between text-xs">
                <StatusBadge status={k} size="sm" />
                <span className="font-mono">{v}</span>
              </div>
            ))}
            {Object.keys(stats.tasks_by_status).length === 0 && <div className="text-[var(--color-text-muted)]">—</div>}
          </div>
        </div>
      </div>
    </SectionCard>
  );
}
