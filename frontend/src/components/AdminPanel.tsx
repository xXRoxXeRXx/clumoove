import { useState, useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import {
  AdjustmentsHorizontalIcon as SlidersHorizontal,
  ArrowLeftIcon as ArrowLeft,
  ChartBarIcon as Activity,
  DocumentTextIcon as ScrollText,
  PresentationChartBarIcon as BarChart3,
  ShieldCheckIcon as ShieldCheck,
  UsersIcon,
} from './icons';
import { useApiError } from '../utils/apiError';
import { useFormat } from '../utils/format';
import { MessageBanner } from './MessageBanner';
import { UsersTab } from './admin/UsersTab';
import { MigrationsTab } from './admin/MigrationsTab';
import { StatsTab } from './admin/StatsTab';
import { AuditTab } from './admin/AuditTab';
import { SystemTab } from './admin/SystemTab';
import type { AdminMessage } from './admin/shared';

type Tab = 'users' | 'migrations' | 'stats' | 'audit' | 'system';

interface AdminPanelProps {
  user: { id?: string; role?: string } | null;
  onBack: () => void;
}

const tabs = [
  ['users', UsersIcon, 'admin.tabs.users'],
  ['migrations', Activity, 'admin.tabs.migrations'],
  ['stats', BarChart3, 'admin.tabs.stats'],
  ['audit', ScrollText, 'admin.tabs.audit'],
  ['system', SlidersHorizontal, 'admin.tabs.system'],
] as const;

export function AdminPanel({ user, onBack }: AdminPanelProps) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const { formatBytes, formatDateTime } = useFormat();

  const [tab, setTab] = useState<Tab>('users');
  const [message, setMessage] = useState<AdminMessage>(null);

  const showError = useCallback((errorCode?: string) => {
    setMessage({ text: translateApiError(errorCode), type: 'error' });
  }, [translateApiError]);

  if (user?.role !== 'ADMIN') return null;

  return (
    <div className="max-w-5xl w-full mx-auto my-4 space-y-6">
      {/* Back Header */}
      <div className="flex items-center justify-between pb-4 border-b border-[var(--color-border)]/50">
        <button
          onClick={onBack}
          className="ui-button-secondary flex items-center gap-2 px-3 py-2 font-medium text-sm cursor-pointer hover:bg-[var(--color-bg-tertiary)]"
        >
          <ArrowLeft className="w-4 h-4" />
          {t('common.back')}
        </button>
        <div className="flex items-center gap-2">
          <ShieldCheck className="w-5 h-5 text-[var(--color-text-primary)]" />
          <h1 className="font-display font-semibold text-xl text-[var(--color-text-primary)] leading-none">{t('admin.title')}</h1>
        </div>
      </div>

      {message && <MessageBanner message={message} />}

      {/* Administration tabs */}
      <div
        className="flex flex-wrap gap-2"
        role="tablist"
        aria-label={t('admin.title')}
        onKeyDown={(event) => {
          if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return;
          event.preventDefault();
          const current = tabs.findIndex(([value]) => value === tab);
          const next = event.key === 'Home' ? 0 : event.key === 'End' ? tabs.length - 1 : (current + (event.key === 'ArrowRight' ? 1 : -1) + tabs.length) % tabs.length;
          const nextTab = tabs[next][0];
          setTab(nextTab);
          document.getElementById(`admin-tab-${nextTab}`)?.focus();
        }}
      >
        {tabs.map(([value, Icon, label]) => (
          <button
            key={value}
            type="button"
            onClick={() => setTab(value)}
            id={`admin-tab-${value}`}
            role="tab"
            aria-selected={tab === value}
            aria-controls={`admin-panel-${value}`}
            tabIndex={tab === value ? 0 : -1}
            className={`flex items-center gap-1.5 px-4 py-2 border font-medium text-sm ${
              tab === value
                ? 'ui-button-primary border-[var(--color-bg-inverse)]'
                : 'ui-button-secondary hover:bg-[var(--color-bg-tertiary)]'
            }`}
          >
            <Icon className="w-4 h-4" aria-hidden="true" />
            {t(label)}
          </button>
        ))}
      </div>

      <div id={`admin-panel-${tab}`} role="tabpanel" aria-labelledby={`admin-tab-${tab}`} className="min-h-[60vh]">
        {tab === 'users' && (
          <UsersTab currentUserID={user?.id} onMessage={setMessage} onError={showError} />
        )}
        {tab === 'migrations' && <MigrationsTab formatBytes={formatBytes} formatDateTime={formatDateTime} />}
        {tab === 'stats' && <StatsTab />}
        {tab === 'audit' && <AuditTab formatDateTime={formatDateTime} />}
        {tab === 'system' && <SystemTab onMessage={setMessage} />}
      </div>
    </div>
  );
}
