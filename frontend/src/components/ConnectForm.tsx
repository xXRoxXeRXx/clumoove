import React, { useState, useEffect, useMemo } from 'react';
import {
  ArrowLeftIcon as ArrowLeft,
  ArrowPathIcon as RefreshCw,
  ArrowRightIcon as ArrowRight,
  CheckCircleIcon as CheckCircle2,
  ExclamationCircleIcon as AlertCircle,
  QuestionMarkCircleIcon as HelpCircle,
} from './icons';
import { useTranslation } from 'react-i18next';
import type { CloudFile, MigrationConfig, ProviderId } from '../types';

import { useApiError } from '../utils/apiError';
import { useOAuthPopup, type OAuthPopupOptions } from '../hooks/useOAuthPopup';
import { hasOutlookPermissions } from '../utils/oauth';
import { updateConnectionProfile } from '../api/profiles';
import { ProfileSelect } from './connect/ProfileSelect';
import { SaveProfileRow } from './connect/SaveProfileRow';
import { ProviderSelector } from './connect/ProviderSelector';
import { ProviderFields } from './connect/ProviderFields';
import {
  createConnectionDraft,
  createConnectionWorkflow,
  type ConnectionDraft,
  type SavedProfileSummary,
  type WorkflowFailure,
} from './connect/connectionWorkflow';

interface ConnectFormProps {
  onConnectSuccess: (config: MigrationConfig, initialFiles: CloudFile[]) => void;
  apiUrl: string;
  localStorageEnabled?: boolean;
  oauthProviders?: Record<string, boolean>;
  onBack?: () => void;
}

type ProviderChoiceId = ProviderId | 'microsoft365';

function toBackendProvider(choice: ProviderChoiceId): ProviderId {
  return choice === 'microsoft365' ? 'onedrive' : choice;
}

function resetDraftForProvider(provider: ProviderId): ConnectionDraft {
  return { ...createConnectionDraft(), provider };
}

export const ConnectForm: React.FC<ConnectFormProps> = ({
  onConnectSuccess,
  apiUrl,
  localStorageEnabled = false,
  oauthProviders = {},
  onBack,
}) => {
  const [sourceDraft, setSourceDraft] = useState<ConnectionDraft>(() => createConnectionDraft());
  const [targetDraft, setTargetDraft] = useState<ConnectionDraft>(() => createConnectionDraft());
  const [sourceChoice, setSourceChoice] = useState<ProviderChoiceId>('nextcloud');
  const [targetChoice, setTargetChoice] = useState<ProviderChoiceId>('nextcloud');

  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [showHelp, setShowHelp] = useState(false);

  // Two-step wizard: step 1 captures the source, step 2 captures the target.
  const [subStep, setSubStep] = useState<1 | 2>(1);
  const [sourceVerified, setSourceVerified] = useState(false);

  // Reusable connection profiles (role-agnostic; usable as source or target)
  const [profiles, setProfiles] = useState<SavedProfileSummary[]>([]);
  const [sourceSaveProfile, setSourceSaveProfile] = useState(false);
  const [sourceProfileName, setSourceProfileName] = useState('');
  const [targetSaveProfile, setTargetSaveProfile] = useState(false);
  const [targetProfileName, setTargetProfileName] = useState('');

  const { t } = useTranslation();
  const translateApiError = useApiError();
  const { openOAuthPopup } = useOAuthPopup(apiUrl);

  const patchSource = (patch: Partial<ConnectionDraft>) => setSourceDraft((prev) => ({ ...prev, ...patch }));
  const patchTarget = (patch: Partial<ConnectionDraft>) => setTargetDraft((prev) => ({ ...prev, ...patch }));

  const getProfile = (id: string) => profiles.find((x) => x.id === id);
  const workflow = useMemo(() => createConnectionWorkflow(), []);

  // Load reusable connection profiles for the dropdowns (non-fatal on failure).
  const reloadProfiles = () => workflow.listProfiles().then(setProfiles);
  useEffect(() => {
    let cancelled = false;
    workflow.listProfiles().then((list) => { if (!cancelled) setProfiles(list); });
    return () => { cancelled = true; };
  }, [workflow]);

  // Apply a stored profile's selection into the form; actual credentials are
  // resolved server-side via source_profile_id / target_profile_id.
  const applyProfile = (role: 'source' | 'target', id: string) => {
    const p = profiles.find((x) => x.id === id);
    if (!p) return;
    if (role === 'source') {
      const scopes = p.oauth_scopes ?? [];
      const backendProvider = p.provider as ProviderId;
      setSourceChoice(backendProvider);
      patchSource({
        provider: backendProvider,
        profileId: id,
        oauthScopes: scopes,
        includeOutlook: hasOutlookPermissions(scopes),
      });
      setSourceSaveProfile(false);
      setSourceProfileName('');
    } else {
      const backendProvider = p.provider as ProviderId;
      setTargetChoice(backendProvider);
      patchTarget({ provider: backendProvider, profileId: id });
      setTargetSaveProfile(false);
      setTargetProfileName('');
    }
  };

  const describeFailure = (failure: WorkflowFailure): string => {
    if (failure.kind === 'validation') return t(failure.messageKey);
    if (failure.kind === 'api') return translateApiError(failure.errorCode);
    return t('connect.errors.networkError');
  };

  const startOAuth = (provider: ProviderId, role: 'source' | 'target', options?: OAuthPopupOptions) => {
    openOAuthPopup(provider, 'connect', {
      onSuccess: (msg) => {
        const scopes = msg.scopes ?? [];
        const patch: Partial<ConnectionDraft> = {
          oauthUser: msg.username || provider,
          url: provider === 'sharepoint' ? '' : provider === 'onedrive' ? 'oauth://onedrive' : `https://api.${provider}.com`,
          username: msg.username || provider,
          password: msg.token,
          refreshToken: msg.refreshToken || '',
          tokenExpiresIn: msg.expiresIn || 3600,
          oauthScopes: scopes,
          includeOutlook: hasOutlookPermissions(scopes),
        };
        if (role === 'source') patchSource(patch);
        else patchTarget(patch);
      },
      onError: (err) => {
        setError(translateApiError(err));
      },
    }, options);
  };

  const reconnectProfileWithOutlook = (profile: SavedProfileSummary) => {
    setError(null);
    openOAuthPopup(profile.provider, 'connect', {
      onSuccess: (msg) => {
        if (!msg.refreshToken || !msg.token) {
          setError(t('settings.connections.testFailed'));
          return;
        }
        void updateConnectionProfile({
          profileId: profile.id,
          payload: {
            password: msg.token,
            refresh_token: msg.refreshToken,
            refresh_token_expires_in: msg.expiresIn,
            oauth_user: msg.username || profile.provider,
            ...(msg.scopes !== undefined ? { oauth_scopes: msg.scopes } : {}),
          },
        }).then((result) => {
          if (result.ok === false) {
            setError(translateApiError(result.errorCode));
            return;
          }
          if (sourceDraft.profileId === profile.id && msg.scopes !== undefined) {
            patchSource({
              oauthScopes: msg.scopes,
              includeOutlook: hasOutlookPermissions(msg.scopes),
            });
          }
          void reloadProfiles();
        });
      },
      onError: (err) => {
        setError(translateApiError(err));
      },
    }, { includeOutlook: true });
  };

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setLoading(true);
    setError(null);
    try {
      const result = await workflow.connect(sourceDraft, targetDraft);
      if ('failure' in result) {
        setError(describeFailure(result.failure));
        return;
      }
      onConnectSuccess(result.config, result.files);

      // Best-effort: persist the connection as a reusable profile
      // when the user opted in. Fire-and-forget; failures are silent.
      const saves: [boolean, ConnectionDraft, string][] = [
        [sourceSaveProfile, sourceDraft, sourceProfileName],
        [targetSaveProfile, targetDraft, targetProfileName],
      ];
      for (const [enabled, draft, name] of saves) {
        if (enabled) workflow.saveProfile(draft, name.trim() || workflow.defaultProfileName(draft)).then((ok) => { if (ok) reloadProfiles(); });
      }
    } finally {
      setLoading(false);
    }
  };

  const verifyAndAdvance = async () => {
    setSourceVerified(false);
    setLoading(true);
    setError(null);
    try {
      const result = await workflow.testSource(sourceDraft);
      if ('failure' in result) {
        setError(describeFailure(result.failure));
        return;
      }
      setSourceVerified(true);
      setSubStep(2);
    } finally {
      setLoading(false);
    }
  };

  const providerOptions = useMemo<{ id: ProviderChoiceId; name: string }[]>(() => [
    { id: 'nextcloud', name: 'Nextcloud' },
    { id: 'opencloud', name: 'OpenCloud' },
    { id: 'seafile', name: 'Seafile' },
    { id: 'webdav', name: 'WebDAV' },
    { id: 'magentacloud', name: 'MagentaCLOUD' },
    { id: 'koofr', name: 'Koofr' },
    { id: 'smb', name: 'SMB/CIFS' },
    { id: 's3', name: 'S3' },
    { id: 'sftp', name: 'SFTP' },
    { id: 'ftp', name: 'FTPS' },
    { id: 'mega', name: 'MEGA' },
    ...(localStorageEnabled ? [{ id: 'immich' as const, name: 'Immich' }] : []),
    ...(oauthProviders.dropbox ? [{ id: 'dropbox' as const, name: 'Dropbox' }] : []),
    ...(oauthProviders.google ? [{ id: 'google' as const, name: 'Google' }] : []),
    ...(oauthProviders.onedrive ? [
      { id: 'onedrive' as const, name: 'OneDrive Personal' },
      { id: 'microsoft365' as const, name: 'Microsoft 365' },
    ] : []),
    ...(oauthProviders.sharepoint ? [{ id: 'sharepoint' as const, name: 'SharePoint' }] : []),
    ...(oauthProviders.hidrive ? [{ id: 'hidrive' as const, name: 'HiDrive' }] : []),
    ...(oauthProviders.box ? [{ id: 'box' as const, name: 'Box' }] : []),
    ...(localStorageEnabled ? [{ id: 'local' as const, name: 'Local' }] : []),
  ], [localStorageEnabled, oauthProviders]);

  return (
    <div className="w-full max-w-5xl mx-auto py-2 space-y-6">

      {/* Wizard header */}
      <div className="flex items-center justify-between border-b border-[var(--color-border)]/50 pb-4">
        {onBack ? (
          <button
            type="button"
            onClick={subStep === 1 ? onBack : () => { setSourceVerified(false); setSubStep(1); }}
            className="ui-button-secondary flex items-center gap-2 px-3 py-2 text-sm font-medium hover:bg-[var(--color-bg-tertiary)]"
          >
            <ArrowLeft className="w-4 h-4" />
            <span>{t('common.back')}</span>
          </button>
        ) : <span />}
        <h1 className="font-display text-xl font-semibold leading-none text-[var(--color-text-primary)]">
          {subStep === 1 ? t('connect.wizardStepSource') : t('connect.wizardStepTarget')}
        </h1>
      </div>

      <form onSubmit={handleSubmit} className="space-y-6">

        {/* Source Host Card */}
        {subStep === 1 && (
          <fieldset key={sourceDraft.provider} className="ui-card ui-view-enter m-0 min-h-[300px] w-full p-6">
            <legend className="sr-only">{t('connect.sourceTitle')}</legend>

            <div className="grid grid-cols-1 md:grid-cols-12 gap-6">
              <div className="md:col-span-6 border-r-0 md:border-r border-[var(--color-border-light)] md:pr-6 space-y-5">
                <ProfileSelect
                  idPrefix="source"
                  profiles={profiles}
                  selectedId={sourceDraft.profileId}
                  onSelect={(id) => applyProfile('source', id)}
                  onClear={() => { patchSource({ profileId: '', oauthScopes: [], includeOutlook: false }); setSourceSaveProfile(false); setSourceProfileName(''); }}
                />

                <ProviderSelector<ProviderChoiceId>
                  providers={providerOptions}
                  selectedProvider={sourceChoice}
                  onSelectProvider={(val) => {
                    setSourceChoice(val);
                    setSourceDraft(resetDraftForProvider(toBackendProvider(val)));
                    setSourceSaveProfile(false);
                    setSourceProfileName('');
                  }}
                  label={t('connect.sourceProvider')}
                />
              </div>

              <div className="md:col-span-6 space-y-5 text-xs text-left">
                <div className="flex justify-end">
                  <button
                    type="button"
                    onClick={() => verifyAndAdvance()}
                    disabled={loading}
                    className="ui-button-primary flex items-center justify-center gap-2 px-5 py-2.5 font-mono text-xs font-bold uppercase tracking-wider disabled:opacity-50 disabled:cursor-not-allowed"
                  >
                    {loading ? (
                      <>
                        <RefreshCw className="w-3.5 h-3.5 animate-spin" />
                        <span>{t('connect.testing')}</span>
                      </>
                    ) : (
                      <>
                        {sourceVerified && <CheckCircle2 className="w-3.5 h-3.5 stroke-[2.5]" />}
                        <span>{t('connect.checkAndContinue')}</span>
                        <ArrowRight className="w-3.5 h-3.5 stroke-[2.5]" />
                      </>
                    )}
                  </button>
                </div>

                {error && (
                  <div role="alert" className="ui-alert ui-alert-error p-3 flex items-start gap-2.5 text-left">
                    <AlertCircle className="w-4 h-4 text-[var(--color-error-text)] shrink-0 mt-0.5" />
                    <div className="text-xs font-semibold text-[var(--color-error-text)] leading-normal">{error}</div>
                  </div>
                )}

                {sourceDraft.profileId ? (
                  <div className="space-y-4 pt-2">
                    <div className="ui-alert ui-alert-success p-4.5 space-y-3">
                      <div className="flex items-center">
                        <span className="text-[10px] font-mono font-bold uppercase tracking-wider text-[var(--color-success-text)] bg-[var(--color-success-bg)] px-2.5 py-1 rounded-full border border-[var(--color-success-border)] flex items-center gap-1.5">
                          {getProfile(sourceDraft.profileId)?.provider.toUpperCase()}
                        </span>
                      </div>
                      <div>
                        <p className="font-display font-bold text-sm text-[var(--color-text-primary)]">
                          {getProfile(sourceDraft.profileId)?.name}
                        </p>
                        <p className="text-xs text-[var(--color-text-muted)] font-sans mt-0.5">
                          {t('settings.connections.usingProfile', { name: getProfile(sourceDraft.profileId)?.name })}
                        </p>
                      </div>
                    </div>
                    {(() => {
                      const selectedProfile = getProfile(sourceDraft.profileId);
                      if (!selectedProfile || selectedProfile.provider !== 'onedrive' || hasOutlookPermissions(selectedProfile.oauth_scopes)) {
                        return null;
                      }
                      return (
                        <button
                          type="button"
                          onClick={() => reconnectProfileWithOutlook(selectedProfile)}
                          className="ui-button-secondary w-full py-2 px-3 text-[11px] font-mono font-bold flex items-center justify-center gap-2"
                        >
                          <RefreshCw className="w-3.5 h-3.5" />
                          {t('connect.reconnectWithOutlook')}
                        </button>
                      );
                    })()}
                  </div>
                ) : (
                  <ProviderFields
                    draft={sourceDraft}
                    onChange={patchSource}
                    idPrefix="source"
                    providerChoice={sourceChoice}
                    onOpenOAuthPopup={(options) => startOAuth(sourceDraft.provider, 'source', options)}
                    onToggleHelp={() => setShowHelp((prev) => !prev)}
                  />
                )}
                {!sourceDraft.profileId && sourceDraft.provider !== 'local' && (
                  <SaveProfileRow
                    idPrefix="source"
                    checked={sourceSaveProfile}
                    saveName={sourceProfileName}
                    onSaveChange={setSourceSaveProfile}
                    onNameChange={setSourceProfileName}
                  />
                )}
              </div>
            </div>
          </fieldset>
        )}

        {/* Target Host Card */}
        {subStep === 2 && (
          <fieldset key={targetDraft.provider} className="ui-card ui-view-enter m-0 min-h-[300px] w-full p-6">
            <legend className="sr-only">{t('connect.targetTitle')}</legend>

            <div className="grid grid-cols-1 md:grid-cols-12 gap-6">
              <div className="md:col-span-6 border-r-0 md:border-r border-[var(--color-border-light)] md:pr-6 space-y-5">
                <ProfileSelect
                  idPrefix="target"
                  profiles={profiles}
                  selectedId={targetDraft.profileId}
                  onSelect={(id) => applyProfile('target', id)}
                  onClear={() => { patchTarget({ profileId: '' }); setTargetSaveProfile(false); setTargetProfileName(''); }}
                />

                <ProviderSelector<ProviderChoiceId>
                  providers={providerOptions}
                  selectedProvider={targetChoice}
                  onSelectProvider={(val) => {
                    setTargetChoice(val);
                    setTargetDraft(resetDraftForProvider(toBackendProvider(val)));
                    setTargetSaveProfile(false);
                    setTargetProfileName('');
                  }}
                  label={t('connect.targetProvider')}
                />
              </div>

              <div className="md:col-span-6 space-y-5 text-xs text-left">
                <div className="flex justify-end">
                  <button
                    type="submit"
                    disabled={loading}
                    className="ui-button-primary flex items-center justify-center gap-2 px-5 py-2.5 font-mono text-xs font-bold uppercase tracking-wider disabled:opacity-50 disabled:cursor-not-allowed"
                  >
                    {loading ? (
                      <>
                        <RefreshCw className="w-3.5 h-3.5 animate-spin" />
                        <span>{t('connect.testing')}</span>
                      </>
                    ) : (
                      <>
                        <span>{t('connect.connectInstances')}</span>
                        <ArrowRight className="w-3.5 h-3.5 stroke-[2.5]" />
                      </>
                    )}
                  </button>
                </div>

                {targetDraft.profileId ? (
                  <div className="space-y-4 pt-2">
                    <div className="ui-alert ui-alert-success p-4.5 space-y-3">
                      <div className="flex items-center">
                        <span className="text-[10px] font-mono font-bold uppercase tracking-wider text-[var(--color-success-text)] bg-[var(--color-success-bg)] px-2.5 py-1 rounded-full border border-[var(--color-success-border)] flex items-center gap-1.5">
                          {getProfile(targetDraft.profileId)?.provider.toUpperCase()}
                        </span>
                      </div>
                      <div>
                        <p className="font-display font-bold text-sm text-[var(--color-text-primary)]">
                          {getProfile(targetDraft.profileId)?.name}
                        </p>
                        <p className="text-xs text-[var(--color-text-muted)] font-sans mt-0.5">
                          {t('settings.connections.usingProfile', { name: getProfile(targetDraft.profileId)?.name })}
                        </p>
                      </div>
                    </div>
                  </div>
                ) : (
                  <ProviderFields
                    draft={targetDraft}
                    onChange={patchTarget}
                    idPrefix="target"
                    providerChoice={targetChoice}
                    onOpenOAuthPopup={(options) => startOAuth(targetDraft.provider, 'target', options)}
                    onToggleHelp={() => setShowHelp((prev) => !prev)}
                  />
                )}
                {!targetDraft.profileId && targetDraft.provider !== 'local' && (
                  <SaveProfileRow
                    idPrefix="target"
                    checked={targetSaveProfile}
                    saveName={targetProfileName}
                    onSaveChange={setTargetSaveProfile}
                    onNameChange={setTargetProfileName}
                  />
                )}
              </div>
            </div>
          </fieldset>
        )}

        {/* Helpful Info Guide Box */}
        {showHelp && (
          <div className="ui-card bg-[var(--color-bg-tertiary)] p-6 max-w-2xl mx-auto text-xs leading-relaxed text-[var(--color-text-secondary)] text-left">
            <h4 className="font-display font-extrabold text-sm text-[var(--color-text-primary)] mb-3 flex items-center gap-1.5">
              <HelpCircle className="w-4 h-4 text-[var(--color-text-link)] shrink-0" />
              <span>{t('connect.appPassword.title')}</span>
            </h4>
            <ol className="list-decimal list-inside space-y-2 text-[var(--color-text-secondary)] pl-1">
              <li>{t('connect.appPassword.step1')}</li>
              <li>{t('connect.appPassword.step2')}</li>
              <li>{t('connect.appPassword.step3')}</li>
              <li>{t('connect.appPassword.step4')}</li>
              <li>{t('connect.appPassword.step5')}</li>
              <li>{t('connect.appPassword.step6')}</li>
            </ol>
          </div>
        )}
      </form>
    </div>
  );
};
