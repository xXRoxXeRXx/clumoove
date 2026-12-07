import { useState, useEffect } from 'react';
import { useTranslation } from 'react-i18next';
import { ChartBarIcon as Activity } from '../icons';
import { adminApi } from '../../api/admin';
import { Badge } from '../Badge';
import { StatusBadge } from '../StatusBadge';
import { LIMIT, Pager, SectionCard } from './shared';

interface UnifiedTransfer {
  id: string;
  type: 'MIGRATION' | 'SYNC';
  owner_email: string;
  status: string;
  source_provider: string;
  target_provider: string;
  processed_files: number;
  total_files: number;
  processed_bytes: number;
  created_at: string;
}

export function MigrationsTab({ formatBytes, formatDateTime }: {
  formatBytes: (n: number) => string;
  formatDateTime: (iso: string) => string;
}) {
  const { t } = useTranslation();
  const [items, setItems] = useState<UnifiedTransfer[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(1);
  const [loading, setLoading] = useState(false);

  useEffect(() => {
    let cancelled = false;
    (async () => {
      setLoading(true);
      const [mRes, sRes] = await Promise.all([
        adminApi.listMigrations({ page, limit: LIMIT }),
        adminApi.listSyncs({ page, limit: LIMIT }),
      ]);
      setLoading(false);
      if (cancelled) return;

      const mItems: UnifiedTransfer[] = (mRes.ok ? mRes.data?.migrations ?? [] : []).map((m) => ({
        id: m.id,
        type: 'MIGRATION',
        owner_email: m.owner_email,
        status: m.status,
        source_provider: m.source_provider,
        target_provider: m.target_provider,
        processed_files: m.processed_files,
        total_files: m.total_files,
        processed_bytes: m.processed_bytes,
        created_at: m.created_at,
      }));

      const sItems: UnifiedTransfer[] = (sRes.ok ? sRes.data?.syncs ?? [] : []).map((s) => ({
        id: s.id,
        type: 'SYNC',
        owner_email: s.owner_email,
        status: s.status,
        source_provider: s.source_provider,
        target_provider: s.target_provider,
        processed_files: s.processed_files,
        total_files: s.total_files,
        processed_bytes: s.processed_bytes,
        created_at: s.created_at,
      }));

      const combined = [...mItems, ...sItems].sort(
        (a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime(),
      );

      setItems(combined);
      setTotal((mRes.ok ? mRes.data?.total ?? 0 : 0) + (sRes.ok ? sRes.data?.total ?? 0 : 0));
    })();
    return () => { cancelled = true; };
  }, [page]);

  const pages = Math.max(1, Math.ceil(total / LIMIT));

  return (
    <SectionCard icon={Activity} title={t('admin.tabs.migrations')}>
      <div className="overflow-x-auto rounded-lg border border-[var(--color-border)]">
        <table className="ui-responsive-table w-full text-xs">
          <thead className="bg-[var(--color-bg-tertiary)]/60 text-[var(--color-text-muted)]">
            <tr>
              <th className="text-left px-3 py-2 font-semibold">{t('admin.migrations.owner')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('admin.transfers.type')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('migrations.status')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('admin.migrations.sourceTarget')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('dashboard.progress')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('admin.migrations.created')}</th>
            </tr>
          </thead>
          <tbody>
            {items.map((m) => (
              <tr key={m.id} className="border-t border-[var(--color-border)]">
                <td data-label={t('admin.migrations.owner')} className="px-3 py-2">{m.owner_email || <span className="text-[var(--color-text-muted)]">—</span>}</td>
                <td data-label={t('admin.transfers.type')} className="px-3 py-2">
                  <Badge size="sm" variant={m.type === 'SYNC' ? 'info' : 'muted'} label={m.type === 'SYNC' ? t('admin.transfers.sync') : t('admin.transfers.migration')} />
                </td>
                <td data-label={t('migrations.status')} className="px-3 py-2"><StatusBadge status={m.status} size="sm" /></td>
                <td data-label={t('admin.migrations.sourceTarget')} className="px-3 py-2">{m.source_provider} → {m.target_provider}</td>
                <td data-label={t('dashboard.progress')} className="px-3 py-2">{m.processed_files}/{m.total_files} · {formatBytes(m.processed_bytes)}</td>
                <td data-label={t('admin.migrations.created')} className="px-3 py-2 text-[var(--color-text-muted)]">{formatDateTime(m.created_at)}</td>
              </tr>
            ))}
            {!loading && items.length === 0 && (
              <tr><td colSpan={6} className="px-3 py-6 text-center text-[var(--color-text-muted)]">{t('migrations.dbEmpty')}</td></tr>
            )}
          </tbody>
        </table>
      </div>
      <Pager page={page} pages={pages} onPage={setPage} />
    </SectionCard>
  );
}
