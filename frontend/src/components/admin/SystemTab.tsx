import { useState, useEffect, useCallback, useRef } from 'react';
import type React from 'react';
import { useTranslation } from 'react-i18next';
import {
  AdjustmentsHorizontalIcon as SlidersHorizontal,
  EnvelopeIcon as Mail,
  KeyIcon,
  LinkIcon,
} from '../icons';
import { useApiError } from '../../utils/apiError';
import { adminApi, type InstanceOAuthSettings, type InstanceOAuthUpdate } from '../../api/admin';
import { useConfirm } from '../../contexts/useConfirm';
import { MessageBanner } from '../MessageBanner';
import { getInstanceSettings, updateInstanceSetting } from '../../api/settings';
import { logger } from '../../utils/logger';
import { Toggle } from '../Toggle';
import { Badge } from '../Badge';
import {
  SectionCard,
  inputCls,
  primaryBtnCls,
  secondaryBtnCls,
  selectCls,
  type AdminMessage,
} from './shared';

export function SystemTab({ onMessage }: {
  onMessage: (m: AdminMessage) => void;
}) {
  const { t } = useTranslation();
  const translateApiError = useApiError();

  const [registrationsEnabled, setRegistrationsEnabled] = useState<boolean>(false);
  const [registrationsLoaded, setRegistrationsLoaded] = useState<boolean>(false);
  const [loading, setLoading] = useState<boolean>(false);
  const [message, setMessage] = useState<AdminMessage>(null);

  const [oauth, setOAuth] = useState<InstanceOAuthSettings | null>(null);
  const [oauthLoading, setOAuthLoading] = useState(true);

  useEffect(() => {
    let cancelled = false;
    const timeoutId = window.setTimeout(() => {
      setRegistrationsLoaded(false);
      void (async () => {
        const result = await getInstanceSettings();
        if (cancelled) return;
        if (result.ok === false) {
          logger.error('Failed to fetch settings', result);
          setMessage({ text: result.networkError ? translateApiError() : translateApiError(result.errorCode), type: 'error' });
          return;
        }
        setRegistrationsEnabled(String(result.data?.registrations_enabled) === 'true');
        setRegistrationsLoaded(true);
      })();
    }, 0);
    return () => {
      cancelled = true;
      window.clearTimeout(timeoutId);
    };
  }, [translateApiError]);

  const loadOAuth = useCallback(async () => {
    setOAuthLoading(true);
    const res = await adminApi.getOAuth();
    setOAuthLoading(false);
    if (res.ok === false) onMessage({ text: translateApiError(res.errorCode), type: 'error' });
    else setOAuth(res.data ?? null);
  }, [onMessage, translateApiError]);

  useEffect(() => {
    const timer = window.setTimeout(() => { void loadOAuth(); }, 0);
    return () => window.clearTimeout(timer);
  }, [loadOAuth]);

  const handleToggleRegistrations = async (checked: boolean) => {
    setMessage(null);
    setLoading(true);
    try {
      const result = await updateInstanceSetting({
        key: 'registrations_enabled',
        value: checked ? 'true' : 'false',
      });

      if (result.ok === false) {
        throw new Error(translateApiError(result.errorCode));
      }

      setRegistrationsEnabled(checked);
      onMessage({
        text: checked ? t('settings.messages.adminSavedOn') : t('settings.messages.adminSavedOff'),
        type: 'success',
      });
    } catch (err) {
      setMessage({ text: (err as Error).message, type: 'error' });
    } finally {
      setLoading(false);
    }
  };

  return (
    <div className="grid md:grid-cols-2 gap-6">
      <div className="space-y-6">
        <SectionCard icon={SlidersHorizontal} title={t('admin.system.title')}>
          <MessageBanner message={message} />

          <div className="flex items-center justify-between p-3.5 bg-[var(--color-bg-tertiary)]/50 border border-[var(--color-border)]/50 rounded-lg">
            <div className="text-left space-y-1 pr-4">
              <h4 className="text-xs font-bold text-[var(--color-text-primary)] font-display">{t('settings.allowRegistrations')}</h4>
              <p className="text-[10px] text-[var(--color-text-muted)] leading-normal">
                {t('settings.allowRegistrationsHint')}
              </p>
            </div>
            <Toggle
              checked={registrationsEnabled}
              disabled={loading || !registrationsLoaded}
              onChange={handleToggleRegistrations}
              label={t('settings.allowRegistrations')}
              hideLabel
            />
          </div>
        </SectionCard>

        <SMTPSettingsCard onMessage={onMessage} />
      </div>

      <div className="space-y-6">
        <OAuthRedirectCard redirectUri={oauth?.redirect_uri ?? ''} loading={oauthLoading} />
        {(oauth?.providers ?? []).map((p) => (
          <OAuthProviderCard key={`${p.provider}-${p.updated_at ?? ''}`} provider={p} onMessage={onMessage} onChanged={() => { void loadOAuth(); }} />
        ))}
      </div>
    </div>
  );
}

function OAuthRedirectCard({ redirectUri, loading }: { redirectUri: string; loading: boolean }) {
  const { t } = useTranslation();
  const [copied, setCopied] = useState(false);

  const copy = async () => {
    try {
      await navigator.clipboard.writeText(redirectUri);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 2000);
    } catch {
      // Clipboard may be unavailable (e.g. insecure context); ignore.
    }
  };

  return (
    <SectionCard icon={LinkIcon} title={t('admin.system.oauth.redirectTitle')}>
      <p className="text-[10px] text-[var(--color-text-muted)] leading-normal">{t('admin.system.oauth.redirectHint')}</p>
      <div className="flex items-center gap-2">
        {loading
          ? <div className="h-9 flex-1 rounded bg-[var(--color-bg-tertiary)] animate-pulse" />
          : (
            <>
              <input readOnly value={redirectUri} aria-label={t('admin.system.oauth.redirectTitle')} className={`${inputCls} font-mono`} />
              <button type="button" onClick={() => void copy()} aria-label={t('admin.system.oauth.copy')} title={t('admin.system.oauth.copy')} className={secondaryBtnCls}>
                {copied ? t('admin.system.oauth.copied') : t('admin.system.oauth.copy')}
              </button>
            </>
          )}
      </div>
    </SectionCard>
  );
}

function OAuthProviderCard({ provider, onMessage, onChanged }: {
  provider: InstanceOAuthSettings['providers'][number];
  onMessage: (m: AdminMessage) => void;
  onChanged: () => void;
}) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const confirm = useConfirm();
  const [saving, setSaving] = useState(false);
  const [clientID, setClientID] = useState(provider.client_id);
  const [clientSecret, setClientSecret] = useState('');

  const save = async () => {
    const trimmed = clientID.trim();
    if (!trimmed) { onMessage({ text: translateApiError('OAUTH_CONFIG_INCOMPLETE'), type: 'error' }); return; }
    if (provider.configured && trimmed !== provider.client_id) {
      if (!await confirm({ message: t('admin.system.oauth.changeConfirm'), confirmLabel: t('admin.system.oauth.save') })) return;
    }
    setSaving(true);
    const body: InstanceOAuthUpdate = { client_id: trimmed };
    if (clientSecret) body.client_secret = clientSecret;
    const res = await adminApi.updateOAuth(provider.provider, body);
    setSaving(false);
    if (res.ok === false) { onMessage({ text: translateApiError(res.errorCode), type: 'error' }); return; }
    onMessage({ text: t('admin.system.oauth.saved'), type: 'success' });
    onChanged();
  };

  const remove = async () => {
    if (!await confirm({ message: t('admin.system.oauth.removeConfirm'), confirmLabel: t('admin.system.oauth.remove') })) return;
    setSaving(true);
    const res = await adminApi.deleteOAuth(provider.provider);
    setSaving(false);
    if (res.ok === false) { onMessage({ text: translateApiError(res.errorCode), type: 'error' }); return; }
    onChanged();
  };

  return (
    <SectionCard icon={KeyIcon} title={t(`admin.system.oauth.providers.${provider.provider}`)}>
      <div className="flex items-center justify-between gap-3">
        <Badge variant={provider.configured ? 'success' : 'muted'} label={provider.configured ? t('admin.system.oauth.configured') : t('admin.system.oauth.notConfigured')} />
      </div>
      <form onSubmit={(e) => { e.preventDefault(); void save(); }} className="grid grid-cols-1 gap-3">
        <label className="text-xs text-[var(--color-text-secondary)]">{t('admin.system.oauth.clientId')}<input required value={clientID} onChange={(e) => setClientID(e.target.value)} className={`${inputCls} mt-1`} /></label>
        <label className="text-xs text-[var(--color-text-secondary)]">{t('admin.system.oauth.clientSecret')}<input type="password" value={clientSecret} placeholder={provider.client_secret_set ? t('admin.system.oauth.secretUnchanged') : ''} onChange={(e) => setClientSecret(e.target.value)} className={`${inputCls} mt-1`} /></label>
        <p className="text-[10px] text-[var(--color-text-muted)] leading-normal">{t('admin.system.oauth.reauthHint')}</p>
        <div className="flex flex-wrap items-end gap-2">
          <button type="submit" disabled={saving} className={primaryBtnCls}>{t('admin.system.oauth.save')}</button>
          {provider.configured && (
            <button type="button" disabled={saving} onClick={() => void remove()} className="ui-button-danger px-3 py-2 text-sm">{t('admin.system.oauth.remove')}</button>
          )}
        </div>
      </form>
    </SectionCard>
  );
}

function SMTPSettingsCard({ onMessage }: { onMessage: (m: AdminMessage) => void }) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const confirm = useConfirm();
  const onMessageRef = useRef(onMessage);
  const translateApiErrorRef = useRef(translateApiError);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [configured, setConfigured] = useState(false);
  const [passwordSet, setPasswordSet] = useState(false);
  const [form, setForm] = useState({ smtp_host: '', smtp_port: '587', smtp_username: '', smtp_password: '', smtp_from_email: '', smtp_from_name: '', smtp_encryption: 'starttls' as 'tls' | 'starttls' });

  useEffect(() => {
    onMessageRef.current = onMessage;
    translateApiErrorRef.current = translateApiError;
  }, [onMessage, translateApiError]);

  const load = useCallback(async () => {
    setLoading(true);
    const result = await adminApi.getSMTP();
    if (result.ok === false) { onMessageRef.current({ text: translateApiErrorRef.current(result.errorCode), type: 'error' }); setLoading(false); return; }
    const cfg = result.data;
    setConfigured(cfg.configured);
    setPasswordSet(cfg.smtp_password_set);
    setForm({ smtp_host: cfg.smtp_host ?? '', smtp_port: String(cfg.smtp_port ?? 587), smtp_username: cfg.smtp_username ?? '', smtp_password: '', smtp_from_email: cfg.smtp_from_email ?? '', smtp_from_name: cfg.smtp_from_name ?? '', smtp_encryption: cfg.smtp_encryption ?? 'starttls' });
    setLoading(false);
  }, []);

  useEffect(() => {
    const timer = window.setTimeout(() => { void load(); }, 0);
    return () => window.clearTimeout(timer);
  }, [load]);

  const update = (key: keyof typeof form, value: string) => setForm((current) => ({ ...current, [key]: value }));

  const submit = async (event: React.FormEvent) => {
    event.preventDefault();
    const port = Number(form.smtp_port);
    if (!Number.isInteger(port) || port < 1 || port > 65535) { onMessage({ text: t('settings.messages.smtpPortRange'), type: 'error' }); return; }
    setSaving(true);
    const body = { ...form, smtp_port: port };
    if (!body.smtp_password) delete (body as { smtp_password?: string }).smtp_password;
    const result = await adminApi.updateSMTP(body);
    setSaving(false);
    if (result.ok === false) { onMessage({ text: translateApiError(result.errorCode), type: 'error' }); return; }
    setConfigured(true);
    setPasswordSet(true);
    setForm((current) => ({ ...current, smtp_password: '' }));
    onMessage({ text: t('admin.system.smtp.saved'), type: 'success' });
  };

  const test = async () => {
    setSaving(true);
    const result = await adminApi.testSMTP();
    setSaving(false);
    onMessage(result.ok === false
      ? { text: translateApiError(result.errorCode), type: 'error' }
      : { text: t('admin.system.smtp.testSent'), type: 'success' });
  };

  const remove = async () => {
    if (!await confirm({ message: t('admin.system.smtp.removeConfirm'), confirmLabel: t('admin.system.smtp.remove') })) return;
    setSaving(true);
    const result = await adminApi.deleteSMTP();
    setSaving(false);
    if (result.ok === false) {
      onMessage({ text: translateApiError(result.errorCode), type: 'error' });
      return;
    }
    setConfigured(false);
    setPasswordSet(false);
    setForm({ smtp_host: '', smtp_port: '587', smtp_username: '', smtp_password: '', smtp_from_email: '', smtp_from_name: '', smtp_encryption: 'starttls' });
    onMessage({ text: t('admin.system.smtp.removed'), type: 'success' });
  };

  return (
    <SectionCard icon={Mail} title={t('admin.system.smtp.title')}>
      <div className="flex items-center justify-between gap-3"><Badge variant={configured ? 'success' : 'muted'} label={configured ? t('admin.system.smtp.configured') : t('admin.system.smtp.notConfigured')} /></div>
      {!loading && (
        <form onSubmit={submit} className="grid grid-cols-1 gap-3">
          <label className="text-xs text-[var(--color-text-secondary)]">{t('settings.smtpHost')}<input required value={form.smtp_host} onChange={(e) => update('smtp_host', e.target.value)} className={`${inputCls} mt-1`} /></label>
          <label className="text-xs text-[var(--color-text-secondary)]">{t('settings.smtpPort')}<input required type="number" min="1" max="65535" value={form.smtp_port} onChange={(e) => update('smtp_port', e.target.value)} className={`${inputCls} mt-1`} /></label>
          <label className="text-xs text-[var(--color-text-secondary)]">{t('settings.smtpUsername')}<input required value={form.smtp_username} onChange={(e) => update('smtp_username', e.target.value)} className={`${inputCls} mt-1`} /></label>
          <label className="text-xs text-[var(--color-text-secondary)]">{t('settings.smtpPassword')}<input type="password" required={!passwordSet} value={form.smtp_password} placeholder={passwordSet ? t('settings.smtpPasswordUnchanged') : ''} onChange={(e) => update('smtp_password', e.target.value)} className={`${inputCls} mt-1`} /></label>
          <label className="text-xs text-[var(--color-text-secondary)]">{t('settings.smtpFromEmail')}<input required type="email" value={form.smtp_from_email} onChange={(e) => update('smtp_from_email', e.target.value)} className={`${inputCls} mt-1`} /></label>
          <label className="text-xs text-[var(--color-text-secondary)]">{t('settings.smtpFromName')}<input value={form.smtp_from_name} onChange={(e) => update('smtp_from_name', e.target.value)} className={`${inputCls} mt-1`} /></label>
          <label className="text-xs text-[var(--color-text-secondary)]">{t('settings.smtpEncryption')}<select value={form.smtp_encryption} onChange={(e) => update('smtp_encryption', e.target.value)} className={`${selectCls} mt-1 w-full`}><option value="starttls">STARTTLS</option><option value="tls">TLS</option></select></label>
          <div className="flex flex-wrap items-end gap-2">
            <button disabled={saving} className={primaryBtnCls}>{t('admin.system.smtp.save')}</button>
            {configured && (
              <>
                <button type="button" disabled={saving} onClick={() => void test()} className={secondaryBtnCls}>{t('admin.system.smtp.test')}</button>
                <button type="button" disabled={saving} onClick={() => void remove()} className="ui-button-danger px-3 py-2 text-sm">{t('admin.system.smtp.remove')}</button>
              </>
            )}
          </div>
        </form>
      )}
    </SectionCard>
  );
}
