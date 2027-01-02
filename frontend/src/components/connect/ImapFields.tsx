import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';
import {
  ArrowPathIcon as RefreshCw,
  CheckCircleIcon as CheckCircle2,
  MagnifyingGlassIcon as Search,
} from '../icons';
import { Button } from '../Button';
import {
  discoverMailSettings,
  extractEmailDomain,
  listMailPresets,
  type MailDiscoverySource,
  type MailPreset,
  type RecommendedOAuthProvider,
} from '../../api/mailDiscovery';
import type { ImapTlsMode } from '../../utils/providerUrls';
import type { ConnectionDraft } from './connectionWorkflow';
import { fieldId, inputCls, labelCls, passwordAutoComplete } from './fieldStyles';

export interface ImapFieldsProps {
  draft: ConnectionDraft;
  editing: boolean;
  onChange: (patch: Partial<ConnectionDraft>) => void;
  idPrefix: string;
  oauthProviders?: Record<string, boolean>;
  onSwitchProvider?: (provider: RecommendedOAuthProvider) => void;
}

interface DiscoveryFeedback {
  status: { source: MailDiscoverySource; providerName?: string } | null;
  hintKey: string;
  recommendedOAuth: RecommendedOAuthProvider | null;
  notFound: boolean;
}

const EMPTY_FEEDBACK: DiscoveryFeedback = {
  status: null,
  hintKey: '',
  recommendedOAuth: null,
  notFound: false,
};

export function ImapFields({
  draft,
  editing,
  onChange,
  idPrefix,
  oauthProviders = {},
  onSwitchProvider,
}: ImapFieldsProps) {
  const { t } = useTranslation();
  const { imap, username, password } = draft;

  const [presets, setPresets] = useState<MailPreset[]>([]);
  const [selectedPresetId, setSelectedPresetId] = useState('');
  const [detecting, setDetecting] = useState(false);
  const [feedback, setFeedback] = useState<DiscoveryFeedback>(EMPTY_FEEDBACK);

  const manualOverrideRef = useRef(false);
  const lastQueriedDomainRef = useRef<string | null>(null);
  const discoverAbortRef = useRef<AbortController | null>(null);

  useEffect(() => {
    let active = true;
    void listMailPresets().then((list) => {
      if (active) {
        setPresets(list);
      }
    });
    return () => {
      active = false;
      discoverAbortRef.current?.abort();
    };
  }, []);

  const updateImapManual = (patch: Partial<ConnectionDraft['imap']>) => {
    manualOverrideRef.current = true;
    setSelectedPresetId('');
    onChange({ imap: { ...imap, ...patch } });
  };

  const selectTlsMode = (tlsMode: ImapTlsMode) => {
    updateImapManual({ tlsMode, port: tlsMode === 'implicit' ? '993' : '143' });
  };

  const handlePresetChange = (presetId: string) => {
    setSelectedPresetId(presetId);
    if (!presetId) {
      manualOverrideRef.current = false;
      lastQueriedDomainRef.current = null;
      setFeedback(EMPTY_FEEDBACK);
      return;
    }
    const preset = presets.find((p) => p.id === presetId);
    if (!preset) return;

    // An explicit preset choice must not be clobbered by a subsequent email blur.
    manualOverrideRef.current = true;
    setFeedback({
      status: { source: 'preset', providerName: preset.name },
      hintKey: preset.hint_key ?? '',
      recommendedOAuth: null,
      notFound: false,
    });
    onChange({
      imap: {
        host: preset.host,
        port: String(preset.port),
        tlsMode: preset.tls_mode,
      },
    });
  };

  const runDiscovery = useCallback(
    async (rawEmail: string, explicit: boolean) => {
      const domain = extractEmailDomain(rawEmail);
      if (!domain) return;

      if (!explicit) {
        if (editing || manualOverrideRef.current) return;
        if (lastQueriedDomainRef.current === domain) return;
      } else {
        manualOverrideRef.current = false;
      }

      lastQueriedDomainRef.current = domain;
      discoverAbortRef.current?.abort();
      const controller = new AbortController();
      discoverAbortRef.current = controller;

      setDetecting(true);
      setFeedback((prev) => ({ ...prev, notFound: false }));

      try {
        const result = await discoverMailSettings(domain, controller.signal);
        if (controller.signal.aborted) return;

        if (!result.ok || !result.data?.found) {
          setFeedback({ ...EMPTY_FEEDBACK, notFound: true });
          return;
        }

        const data = result.data;
        setFeedback({
          status: data.source ? { source: data.source, providerName: data.provider_name } : null,
          hintKey: data.hint_key ?? '',
          recommendedOAuth: data.recommended_oauth_provider ?? null,
          notFound: false,
        });

        if (!manualOverrideRef.current && data.host && data.port && data.tls_mode) {
          const matchingPreset = presets.find(
            (p) => p.host === data.host && p.port === data.port && p.tls_mode === data.tls_mode,
          );
          setSelectedPresetId(matchingPreset?.id ?? '');
          onChange({
            imap: {
              host: data.host,
              port: String(data.port),
              tlsMode: data.tls_mode,
            },
          });
        }
      } catch {
        if (!controller.signal.aborted) {
          setFeedback({ ...EMPTY_FEEDBACK, notFound: true });
        }
      } finally {
        if (!controller.signal.aborted) {
          setDetecting(false);
        }
      }
    },
    [editing, onChange, presets],
  );

  const canDetect = Boolean(extractEmailDomain(username));
  const showOAuthSwitchBanner = Boolean(
    feedback.recommendedOAuth && oauthProviders[feedback.recommendedOAuth] && onSwitchProvider,
  );

  const renderStatusText = () => {
    if (!feedback.status) return null;
    if (feedback.status.providerName) {
      return t('connect.imapDiscovery.detectedProvider', { provider: feedback.status.providerName });
    }
    return t(`connect.imapDiscovery.source.${feedback.status.source}`);
  };

  const hintTranslationKey = feedback.hintKey ? `connect.imapHints.${feedback.hintKey}` : '';

  return (
    <>
      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'username')} className={labelCls}>
          {t('connect.imapEmailAddress')}
        </label>
        <div className="flex gap-2">
          <input
            id={fieldId(idPrefix, 'username')}
            type="text"
            autoComplete="username"
            required
            value={username}
            onChange={(e) => onChange({ username: e.target.value })}
            onBlur={(e) => void runDiscovery(e.target.value, false)}
            className={inputCls}
            placeholder={t('connect.imapUsernamePlaceholder')}
          />
          <Button
            type="button"
            variant="secondary"
            size="sm"
            disabled={!canDetect || detecting}
            loading={detecting}
            onClick={() => void runDiscovery(username, true)}
            className="shrink-0"
          >
            {detecting ? (
              <RefreshCw className="w-3.5 h-3.5 animate-spin" />
            ) : (
              <Search className="w-3.5 h-3.5" />
            )}
            <span>{t('connect.imapDiscovery.detectButton')}</span>
          </Button>
        </div>
      </div>

      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'imap-preset')} className={labelCls}>
          {t('connect.imapPresetLabel')}
        </label>
        <select
          id={fieldId(idPrefix, 'imap-preset')}
          value={selectedPresetId}
          onChange={(e) => handlePresetChange(e.target.value)}
          className={inputCls}
        >
          <option value="">{t('connect.imapPresetCustom')}</option>
          {presets.map((preset) => (
            <option key={preset.id} value={preset.id}>
              {preset.name}
            </option>
          ))}
        </select>
      </div>

      {feedback.status && (
        <p className="flex items-center gap-1.5 text-[11px] text-[var(--color-text-success)] font-sans">
          <CheckCircle2 className="w-3.5 h-3.5 shrink-0" />
          <span>{renderStatusText()}</span>
        </p>
      )}

      {feedback.notFound && (
        <p className="text-[11px] text-[var(--color-text-secondary)] font-sans">
          {t('connect.imapDiscovery.notFound')}
        </p>
      )}

      {showOAuthSwitchBanner && feedback.recommendedOAuth && onSwitchProvider && (
        <div className="space-y-2 rounded-md border border-[var(--color-border)] bg-[var(--color-bg-tertiary)] p-3">
          <p className="text-xs text-[var(--color-text-primary)] font-sans leading-relaxed">
            {t(`connect.imapDiscovery.oauthBanner.${feedback.recommendedOAuth}`)}
          </p>
          <Button
            type="button"
            variant="secondary"
            size="sm"
            onClick={() => onSwitchProvider(feedback.recommendedOAuth!)}
          >
            {t(`connect.imapDiscovery.oauthSwitchButton.${feedback.recommendedOAuth}`)}
          </Button>
        </div>
      )}

      {hintTranslationKey && (
        <Banner status="info" title={t(hintTranslationKey)} />
      )}

      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'password')} className={labelCls}>
          {t('connect.imapPassword')}
        </label>
        <input
          id={fieldId(idPrefix, 'password')}
          type="password"
          autoComplete={passwordAutoComplete(editing)}
          value={password}
          onChange={(e) => onChange({ password: e.target.value })}
          className={inputCls}
          placeholder={editing ? `•••• (${t('settings.smtpPasswordUnchanged')})` : t('connect.imapPasswordPlaceholder')}
          required={!editing}
        />
        {editing && (
          <p className="text-[10px] text-[var(--color-text-muted)] font-sans">
            {t('settings.connections.saveProfileHint')}
          </p>
        )}
      </div>

      <div className="grid grid-cols-1 gap-4 sm:grid-cols-3">
        <div className="space-y-1.5 sm:col-span-2">
          <label htmlFor={fieldId(idPrefix, 'imap-host')} className={labelCls}>
            {t('connect.serverHost')}
          </label>
          <input
            id={fieldId(idPrefix, 'imap-host')}
            type="text"
            required
            value={imap.host}
            onChange={(e) => updateImapManual({ host: e.target.value })}
            className={inputCls}
            placeholder="imap.example.com"
          />
        </div>
        <div className="space-y-1.5">
          <label htmlFor={fieldId(idPrefix, 'imap-port')} className={labelCls}>
            {t('connect.port')}
          </label>
          <input
            id={fieldId(idPrefix, 'imap-port')}
            type="number"
            min="1"
            max="65535"
            step="1"
            inputMode="numeric"
            required
            value={imap.port}
            onChange={(e) => updateImapManual({ port: e.target.value })}
            className={inputCls}
            placeholder={imap.tlsMode === 'implicit' ? '993' : '143'}
          />
        </div>
      </div>

      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'imap-tls-mode')} className={labelCls}>
          {t('connect.imapTlsMode')}
        </label>
        <select
          id={fieldId(idPrefix, 'imap-tls-mode')}
          value={imap.tlsMode}
          onChange={(e) => selectTlsMode(e.target.value as ImapTlsMode)}
          className={inputCls}
        >
          <option value="implicit">{t('connect.imapImplicitTls')}</option>
          <option value="starttls">{t('connect.imapStartTls')}</option>
        </select>
        <p className="text-[10px] text-[var(--color-text-muted)] font-sans">
          {t('connect.imapTlsHint')}
        </p>
      </div>
    </>
  );
}
