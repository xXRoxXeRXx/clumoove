import { useState, useEffect } from 'react';
import { useTranslation } from 'react-i18next';
import { Card } from '@astryxdesign/core/Card';
import {
  EnvelopeIcon as Mail,
  LinkIcon as Plug,
} from '../icons';
import { useApiError } from '../../utils/apiError';
import { apiErrorMessage } from '../../utils/apiClient';
import { getNotificationSettings, testNotificationSetting, updateNotificationSetting } from '../../api/settings';
import { Button } from '../Button';
import { MessageBanner, type MessageState } from '../MessageBanner';
import { Toggle } from '../Toggle';
import {
  inputCls,
  sectionTitleCls,
} from './shared';

type PushChannel = 'gotify' | 'ntfy' | 'telegram' | 'discord';

export function NotificationsTab() {
  const { t } = useTranslation();
  const translateApiError = useApiError();

  const [smtpLoading, setSmtpLoading] = useState<boolean>(false);
  const [smtpMessage, setSmtpMessage] = useState<MessageState>(null);
  const [emailAvailable, setEmailAvailable] = useState(false);
  const [smtpNotify, setSmtpNotify] = useState(true);
  const [pushConfigs, setPushConfigs] = useState<Record<PushChannel, Record<string, string>>>({
    gotify: { url: '', token: '' },
    ntfy: { url: '', topic: '', token: '', priority: '' },
    telegram: { bot_token: '', chat_id: '' },
    discord: { webhook_url: '' },
  });
  const [pushEnabled, setPushEnabled] = useState<Record<PushChannel, boolean>>({
    gotify: false,
    ntfy: false,
    telegram: false,
    discord: false,
  });
  const [pushLoading, setPushLoading] = useState<PushChannel | null>(null);
  const [pushMessage, setPushMessage] = useState<MessageState>(null);

  useEffect(() => {
    let cancelled = false;
    getNotificationSettings<{ email_available?: boolean; channels?: Array<{ type: string; enabled: boolean; config?: Record<string, string> }> }>()
      .then((result) => {
        if (result.ok === false) throw result;
        const data = result.data;
        if (cancelled) return;
        setEmailAvailable(Boolean(data.email_available));
        const email = (data.channels || []).find((channel: { type: string }) => channel.type === 'email');
        setSmtpNotify(email?.enabled !== false);
        (['gotify', 'ntfy', 'telegram', 'discord'] as PushChannel[]).forEach((type) => {
          const channel = (data.channels || []).find((item: { type: string }) => item.type === type);
          if (!channel) return;
          setPushEnabled((current) => ({ ...current, [type]: channel.enabled }));
          const editable = Object.fromEntries(Object.entries(channel.config || {}).filter(([key]) => !key.endsWith('_set')));
          setPushConfigs((current) => ({ ...current, [type]: { ...current[type], ...editable } }));
        });
      })
      .catch(() => { if (!cancelled) setEmailAvailable(false); });
    return () => { cancelled = true; };
  }, []);

  const handleEmailNotificationToggle = async (enabled: boolean) => {
    setSmtpLoading(true);
    try {
      const result = await updateNotificationSetting({ type: 'email', enabled });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('common.error')));
      setSmtpNotify(enabled);
    } catch (err) {
      setSmtpMessage({ text: (err as Error).message, type: 'error' });
    } finally {
      setSmtpLoading(false);
    }
  };

  const savePushChannel = async (type: PushChannel, test = false) => {
    setPushMessage(null);
    setPushLoading(type);
    try {
      const request = { type, enabled: pushEnabled[type], config: pushConfigs[type] };
      const result = test ? await testNotificationSetting(request) : await updateNotificationSetting(request);
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('common.error')));
      setPushMessage({ text: test ? t('settings.notificationTestSent') : t('settings.notificationSaved'), type: 'success' });
      if (!test) {
        setPushConfigs((current) => ({ ...current, [type]: { ...current[type], token: '', bot_token: '', webhook_url: '' } }));
      }
    } catch (err) {
      setPushMessage({ text: (err as Error).message, type: 'error' });
    } finally {
      setPushLoading(null);
    }
  };

  const renderPushChannel = (type: PushChannel, fields: Array<{ key: string; label: string; secret?: boolean; placeholder?: string }>) => (
    <Card padding={6} key={type}>
      <div className="space-y-4">
        <div className="flex items-center justify-between gap-3 pb-3 border-b border-[var(--color-border)]">
          <div className="flex items-center gap-2">
            <Plug className="w-4 h-4 text-[var(--color-text-secondary)]" />
            <h3 className={sectionTitleCls}>{type === 'ntfy' ? 'ntfy' : type[0].toUpperCase() + type.slice(1)}</h3>
          </div>
          <label className="flex items-center gap-2 text-xs font-medium text-[var(--color-text-secondary)]">
            <input
              type="checkbox"
              checked={pushEnabled[type]}
              onChange={(e) => setPushEnabled((current) => ({ ...current, [type]: e.target.checked }))}
            />{' '}
            {t('settings.notificationEnabled')}
          </label>
        </div>
        {fields.map((field) => (
          <div className="space-y-1.5" key={field.key}>
            <label className="ui-field-label">{field.label}</label>
            <input
              type={field.secret ? 'password' : 'text'}
              value={pushConfigs[type][field.key] || ''}
              placeholder={field.placeholder || (field.secret ? t('settings.notificationSecretHint') : '')}
              onChange={(e) => setPushConfigs((current) => ({ ...current, [type]: { ...current[type], [field.key]: e.target.value } }))}
              className={inputCls}
            />
          </div>
        ))}
        <div className="flex gap-2.5">
          <Button variant="primary" loading={pushLoading === type} disabled={pushLoading !== null} onClick={() => savePushChannel(type)} className="flex-1">
            {pushLoading === type ? t('settings.saving') : t('settings.notificationSave')}
          </Button>
          <Button variant="secondary" disabled={pushLoading !== null} onClick={() => savePushChannel(type, true)}>
            {t('settings.notificationTest')}
          </Button>
        </div>
      </div>
    </Card>
  );

  return (
    <div className="grid md:grid-cols-2 gap-6">
      {emailAvailable && (
        <Card padding={6}>
          <div className="space-y-5">
            <div className="flex items-center justify-between gap-4">
              <div>
                <div className="flex items-center gap-2">
                  <Mail className="w-4 h-4 text-[var(--color-text-secondary)]" aria-hidden="true" />
                  <h3 className={sectionTitleCls}>{t('settings.emailNotifications')}</h3>
                </div>
                <p className="mt-2 text-xs text-[var(--color-text-secondary)]">{t('settings.smtpNotifyHint')}</p>
              </div>
              <Toggle checked={smtpNotify} disabled={smtpLoading} onChange={handleEmailNotificationToggle} label={t('settings.smtpNotify')} />
            </div>
            <MessageBanner message={smtpMessage} />
          </div>
        </Card>
      )}
      <div className="space-y-6">
        <MessageBanner message={pushMessage} />
        {renderPushChannel('gotify', [
          { key: 'url', label: t('settings.notificationUrl'), placeholder: 'https://gotify.example.com' },
          { key: 'token', label: t('settings.notificationToken'), secret: true },
        ])}
        {renderPushChannel('ntfy', [
          { key: 'url', label: t('settings.notificationUrl'), placeholder: 'https://ntfy.sh' },
          { key: 'topic', label: t('settings.notificationTopic'), placeholder: 'clumoove' },
          { key: 'token', label: t('settings.notificationToken'), secret: true },
          { key: 'priority', label: t('settings.notificationPriority'), placeholder: 'default' },
        ])}
        {renderPushChannel('telegram', [
          { key: 'bot_token', label: t('settings.telegramBotToken'), secret: true },
          { key: 'chat_id', label: t('settings.telegramChatId') },
        ])}
        {renderPushChannel('discord', [
          { key: 'webhook_url', label: t('settings.discordWebhookUrl'), secret: true },
        ])}
      </div>
    </div>
  );
}
