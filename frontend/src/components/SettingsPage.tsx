import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  ArrowLeftIcon as ArrowLeft,
  Cog6ToothIcon as Settings,
  EnvelopeIcon as Mail,
  InformationCircleIcon as Info,
  LinkIcon as Plug,
  SwatchIcon as Palette,
  UserIcon as User,
} from './icons';
import { ConnectionManager } from './ConnectionManager';
import { AccountTab } from './settings/AccountTab';
import { AppearanceTab } from './settings/AppearanceTab';
import { NotificationsTab } from './settings/NotificationsTab';
import { AboutTab } from './settings/AboutTab';
import type { SettingsTab, SettingsUser } from './settings/shared';

export type { SettingsTab } from './settings/shared';

interface SettingsPageProps {
  apiUrl: string;
  user: SettingsUser | null;
  onBack: () => void;
  onUpdateUser: (updatedUser: Partial<SettingsUser>) => void;
  localStorageEnabled?: boolean;
  oauthProviders?: Record<string, boolean>;
  initialTab?: SettingsTab;
}

const tabs = ['account', 'connections', 'appearance', 'notifications', 'about'] as const;

const tabItems = [
  ['account', User, 'settings.tabs.account'],
  ['connections', Plug, 'settings.tabs.connections'],
  ['appearance', Palette, 'settings.tabs.appearance'],
  ['notifications', Mail, 'settings.tabs.notifications'],
  ['about', Info, 'settings.tabs.about'],
] as const;

export function SettingsPage({
  apiUrl,
  user,
  onBack,
  onUpdateUser,
  localStorageEnabled = false,
  oauthProviders = {},
  initialTab = 'account',
}: SettingsPageProps) {
  const { t } = useTranslation();
  const [tab, setTab] = useState<SettingsTab>(initialTab);

  return (
    <div className="max-w-5xl w-full mx-auto my-4 space-y-6">
      {/* Back Header */}
      <div className="flex items-center justify-between pb-4 border-b border-[var(--color-border)]/50">
        <button
          onClick={onBack}
          className="ui-button-secondary flex items-center gap-2 px-3 py-2 text-sm font-medium hover:bg-[var(--color-bg-tertiary)]"
        >
          <ArrowLeft className="w-4 h-4" aria-hidden="true" />
          {t('settings.back')}
        </button>
        <div className="flex items-center gap-2">
          <Settings className="w-5 h-5 text-[var(--color-text-primary)]" aria-hidden="true" />
          <h1 className="font-display font-semibold text-xl text-[var(--color-text-primary)] leading-none">{t('settings.title')}</h1>
        </div>
      </div>

      {/* Settings Tabs */}
      <div
        className="flex flex-wrap gap-2"
        role="tablist"
        aria-label={t('settings.title')}
        onKeyDown={(event) => {
          if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return;
          event.preventDefault();
          const current = tabs.indexOf(tab);
          const next = event.key === 'Home' ? 0 : event.key === 'End' ? tabs.length - 1 : (current + (event.key === 'ArrowRight' ? 1 : -1) + tabs.length) % tabs.length;
          setTab(tabs[next]);
          document.getElementById(`settings-tab-${tabs[next]}`)?.focus();
        }}
      >
        {tabItems.map(([key, Icon, label]) => (
          <button
            key={key}
            onClick={() => setTab(key)}
            id={`settings-tab-${key}`}
            role="tab"
            aria-selected={tab === key}
            aria-controls={`settings-panel-${key}`}
            tabIndex={tab === key ? 0 : -1}
            className={`flex items-center gap-1.5 px-4 py-2 border font-medium text-sm ${
              tab === key
                ? 'ui-button-primary border-[var(--color-bg-inverse)]'
                : 'ui-button-secondary hover:bg-[var(--color-bg-tertiary)]'
            }`}
          >
            <Icon className="w-4 h-4" aria-hidden="true" />
            {t(label)}
          </button>
        ))}
      </div>

      {/* Tab Content */}
      <div key={tab} id={`settings-panel-${tab}`} role="tabpanel" aria-labelledby={`settings-tab-${tab}`} className="ui-view-enter min-h-[60vh]">
        {tab === 'account' && <AccountTab user={user} onUpdateUser={onUpdateUser} />}
        {tab === 'appearance' && <AppearanceTab />}
        {tab === 'notifications' && <NotificationsTab />}
        {tab === 'about' && <AboutTab />}
        {tab === 'connections' && (
          <div className="grid md:grid-cols-2 gap-6">
            <ConnectionManager apiUrl={apiUrl} localStorageEnabled={localStorageEnabled} oauthProviders={oauthProviders} />
          </div>
        )}
      </div>
    </div>
  );
}
