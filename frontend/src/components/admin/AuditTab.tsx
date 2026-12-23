import { useState, useEffect } from 'react';
import { useTranslation } from 'react-i18next';
import {
  ArrowPathIcon as RefreshCw,
  DocumentTextIcon as ScrollText,
} from '../icons';
import { adminApi, type AuditEntry } from '../../api/admin';
import { Badge } from '../Badge';
import { Button } from '../Button';
import { LIMIT, Pager, SectionCard, selectCls } from './shared';

const AUDIT_ACTIONS: string[] = [
  'LOGIN_SUCCESS', 'LOGIN_FAILED', 'REGISTRATION', 'USER_CREATED', 'USER_SUSPENDED', 'USER_REACTIVATED',
  'USER_DELETED', 'USER_ROLE_CHANGED', 'MIGRATION_CREATED', 'MIGRATION_STARTED', 'MIGRATION_COMPLETED',
  'MIGRATION_FAILED', 'MIGRATION_PAUSED', 'MIGRATION_RESUMED', 'MIGRATION_CANCELLED', 'MIGRATION_DELETED',
  'SYNC_CREATED', 'SYNC_STARTED', 'SYNC_COMPLETED', 'SYNC_FAILED', 'SYNC_PAUSED', 'SYNC_RESUMED', 'SYNC_DELETED',
  'SETTING_UPDATED', '2FA_ENABLED', '2FA_DISABLED', '2FA_VERIFIED', '2FA_FAILED',
  'PASSWORD_RESET_REQUESTED', 'PASSWORD_RESET_COMPLETED', 'EMAIL_CHANGE_REQUESTED', 'EMAIL_CHANGED',
];

export function AuditTab({ formatDateTime }: {
  formatDateTime: (iso: string) => string;
}) {
  const { t } = useTranslation();
  const [entries, setEntries] = useState<AuditEntry[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(1);
  const [action, setAction] = useState('');
  const [userID, setUserID] = useState('');
  const [from, setFrom] = useState('');
  const [to, setTo] = useState('');
  const [loading, setLoading] = useState(false);

  useEffect(() => {
    let cancelled = false;
    (async () => {
      setLoading(true);
      const res = await adminApi.auditLog({
        page, limit: LIMIT, action: action || undefined, user_id: userID || undefined, from: from || undefined, to: to || undefined,
      });
      setLoading(false);
      if (res.ok && !cancelled) {
        setEntries(res.data?.entries ?? []);
        setTotal(res.data?.total ?? 0);
      }
    })();
    return () => { cancelled = true; };
  }, [page, action, userID, from, to]);

  const pages = Math.max(1, Math.ceil(total / LIMIT));

  return (
    <SectionCard icon={ScrollText} title={t('admin.tabs.audit')}>
      <div className="flex flex-wrap items-center gap-2">
        <select
          value={action}
          aria-label={t('admin.audit.allActions')}
          onChange={(e) => { setAction(e.target.value); setPage(1); }}
          className={selectCls}
        >
          <option value="">{t('admin.audit.allActions')}</option>
          {AUDIT_ACTIONS.map((a) => <option key={a} value={a}>{t(`admin.audit.actions.${a}`)}</option>)}
        </select>
        <input
          value={userID}
          aria-label={t('admin.audit.userId')}
          onChange={(e) => { setUserID(e.target.value); setPage(1); }}
          placeholder={t('admin.audit.userId')}
          className="ui-input w-44 px-3 py-2 text-sm font-sans"
        />
        <input
          type="date"
          aria-label={t('admin.audit.when')}
          value={from}
          onChange={(e) => { setFrom(e.target.value); setPage(1); }}
          className={selectCls}
        />
        <input
          type="date"
          aria-label={t('admin.audit.when')}
          value={to}
          onChange={(e) => { setTo(e.target.value); setPage(1); }}
          className={selectCls}
        />
        <Button
          variant="icon"
          size="sm"
          ariaLabel={t('common.refresh')}
          onClick={() => { setPage(1); }}
        >
          <RefreshCw className="w-3.5 h-3.5" />
        </Button>
      </div>

      <div className="overflow-x-auto rounded-lg border border-[var(--color-border)]">
        <table className="ui-responsive-table w-full text-xs">
          <thead className="bg-[var(--color-bg-tertiary)]/60 text-[var(--color-text-muted)]">
            <tr>
              <th className="text-left px-3 py-2 font-semibold">{t('admin.audit.when')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('admin.audit.action')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('admin.audit.actor')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('admin.audit.target')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('admin.audit.ip')}</th>
            </tr>
          </thead>
          <tbody>
            {entries.map((e) => (
              <tr key={e.id} className="border-t border-[var(--color-border)]">
                <td data-label={t('admin.audit.when')} className="px-3 py-2 text-[var(--color-text-muted)] whitespace-nowrap">{formatDateTime(e.created_at)}</td>
                <td data-label={t('admin.audit.action')} className="px-3 py-2"><Badge size="sm" variant="muted" label={t(`admin.audit.actions.${e.action}`)} /></td>
                <td data-label={t('admin.audit.actor')} className="px-3 py-2 text-xs">{e.user_id ? e.user_id.slice(0, 8) : '—'}</td>
                <td data-label={t('admin.audit.target')} className="px-3 py-2 text-xs max-w-[160px] truncate" title={e.target}>{e.target || '—'}</td>
                <td data-label={t('admin.audit.ip')} className="px-3 py-2 text-xs">{e.ip || '—'}</td>
              </tr>
            ))}
            {!loading && entries.length === 0 && (
              <tr><td colSpan={5} className="px-3 py-6 text-center text-[var(--color-text-muted)]">{t('migrations.dbEmpty')}</td></tr>
            )}
          </tbody>
        </table>
      </div>

      <Pager page={page} pages={pages} onPage={setPage} />
    </SectionCard>
  );
}
