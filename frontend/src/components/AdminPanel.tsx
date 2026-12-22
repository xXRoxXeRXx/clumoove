import { useState, useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import { Tab, TabList } from '@astryxdesign/core/TabList';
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
import { Button } from './Button';
import { MessageBanner } from './MessageBanner';
import { UsersTab } from './admin/UsersTab';
import { MigrationsTab } from './admin/MigrationsTab';
import { StatsTab } from './admin/StatsTab';
import { AuditTab } from './admin/AuditTab';
import { SystemTab } from './admin/SystemTab';
import type { AdminMessage } from './admin/shared';

type TabKey = 'users' | 'migrations' | 'stats' | 'audit' | 'system';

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

  const [tab, setTab] = useState<TabKey>('users');
  const [message, setMessage] = useState<AdminMessage>(null);

  const showError = useCallback((errorCode?: string) => {
    setMessage({ text: translateApiError(errorCode), type: 'error' });
  }, [translateApiError]);

  if (user?.role !== 'ADMIN') return null;

  return (
    <div className="max-w-5xl w-full mx-auto my-4 space-y-6">
      {/* Back Header */}
      <div className="flex items-center justify-between pb-4 border-b border-[var(--color-border)]">
        <Button variant="secondary" onClick={onBack}>
          <ArrowLeft className="w-4 h-4" aria-hidden="true" />
          {t('common.back')}
        </Button>
        <div className="flex items-center gap-2">
          <ShieldCheck className="w-5 h-5 text-[var(--color-text-primary)]" aria-hidden="true" />
          <h1 className="font-display font-semibold text-xl text-[var(--color-text-primary)] leading-none">{t('admin.title')}</h1>
        </div>
      </div>

      {message && <MessageBanner message={message} />}

      {/* Administration tabs */}
      <div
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
        <TabList
          role="tablist"
          value={tab}
          onChange={(next) => setTab(next as TabKey)}
          hasDivider
          aria-label={t('admin.title')}
        >
          {tabs.map(([value, Icon, label]) => (
            <Tab
              key={value}
              id={`admin-tab-${value}`}
              value={value}
              label={t(label)}
              panelId={`admin-panel-${value}`}
              icon={<Icon className="w-4 h-4" aria-hidden="true" />}
            />
          ))}
        </TabList>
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
