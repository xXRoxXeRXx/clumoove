import React, { useState, useEffect, useCallback, useId, useRef, useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import { Badge } from '@astryxdesign/core/Badge';
import { Card } from '@astryxdesign/core/Card';
import { DialogHeader } from '@astryxdesign/core/Dialog';
import { EmptyState } from '@astryxdesign/core/EmptyState';
import { useApiError } from '../utils/apiError';
import { useConfirm } from '../contexts/useConfirm';
import { createConnectionProfile, deleteConnectionProfile, testConnectionProfile, updateConnectionProfile } from '../api/profiles';
import { listConnectionProfiles, type ConnectionProfilePublic } from '../api/profiles';
import { Button } from './Button';
import { MessageBanner, type MessageState } from './MessageBanner';
import { LoadingIndicator } from './LoadingIndicator';
import { useOAuthPopup, type OAuthPopupOptions } from '../hooks/useOAuthPopup';
import { hasOutlookPermissions } from '../utils/oauth';
import { LinkIcon as Plug } from './icons';
import {
  hydrateConnectionDraft,
  prepareProfilePayload,
  type ConnectionDraft,
} from './connect/connectionWorkflow';
import { ProviderFields } from './connect/ProviderFields';
import { ProviderIcon } from './connect/ProviderIcon';
import { ProviderSelector } from './connect/ProviderSelector';
import { isOAuthProvider, type ProviderId } from '../types';

export interface ConnectionManagerProps {
  apiUrl: string;
  localStorageEnabled?: boolean;
  oauthProviders?: Record<string, boolean>;
}

type ProviderChoiceId = ProviderId | 'microsoft365';

function toBackendProvider(choice: ProviderChoiceId): ProviderId {
  return choice === 'microsoft365' ? 'onedrive' : choice;
}

const isAbortError = (error: unknown) => error instanceof DOMException && error.name === 'AbortError';

function useRequestAbortController() {
  const controllersRef = useRef(new Set<AbortController>());

  useEffect(() => () => {
    controllersRef.current.forEach((controller) => controller.abort());
    controllersRef.current.clear();
  }, []);

  const create = useCallback(() => {
    const controller = new AbortController();
    controllersRef.current.add(controller);
    return controller;
  }, []);
  const release = useCallback((controller: AbortController) => {
    controllersRef.current.delete(controller);
  }, []);

  return { create, release };
}

function formatExpiry(expiresAt?: string | null): number | null {
  if (!expiresAt) return null;
  const t = new Date(expiresAt).getTime();
  if (isNaN(t)) return null;
  const days = Math.round((t - Date.now()) / (1000 * 60 * 60 * 24));
  return days < 0 ? -1 : days;
}

export function ConnectionManager({ apiUrl, localStorageEnabled = false, oauthProviders = {} }: ConnectionManagerProps) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const confirm = useConfirm();
  const { create: createRequestController, release: releaseRequestController } = useRequestAbortController();

  const [profiles, setProfiles] = useState<ConnectionProfilePublic[]>([]);
  const [loading, setLoading] = useState<boolean>(true);
  const [message, setMessage] = useState<MessageState>(null);
  const [editing, setEditing] = useState<ConnectionProfilePublic | null>(null);
  const [creating, setCreating] = useState<boolean>(false);

  const loadProfiles = useCallback(() => {
    const controller = createRequestController();
    void listConnectionProfiles(controller.signal)
      .then((result) => {
        if (result.ok === false) throw new Error('profiles request failed');
        if (!controller.signal.aborted) {
          setProfiles(result.data.profiles ?? []);
          setLoading(false);
        }
      })
      .catch((error) => {
        if (!controller.signal.aborted && !isAbortError(error)) {
          setProfiles([]);
          setLoading(false);
        }
      })
      .finally(() => releaseRequestController(controller));
  }, [createRequestController, releaseRequestController]);

  useEffect(() => {
    loadProfiles();
  }, [loadProfiles]);

  const handleDelete = async (p: ConnectionProfilePublic) => {
    const ok = await confirm({ message: t('settings.connections.deleteConfirm') });
    if (!ok) return;
    setMessage(null);
    const controller = createRequestController();
    try {
      const result = await deleteConnectionProfile({ profileId: p.id, signal: controller.signal });
      if (result.ok === false) {
        throw new Error(translateApiError(result.errorCode));
      }
      if (!controller.signal.aborted) {
        setMessage({ text: t('settings.connections.deleted'), type: 'success' });
        void loadProfiles();
      }
    } catch (err) {
      if (!controller.signal.aborted && !isAbortError(err)) {
        setMessage({ text: (err as Error).message, type: 'error' });
      }
    } finally {
      releaseRequestController(controller);
    }
  };

  const handleTest = async (p: ConnectionProfilePublic) => {
    setMessage(null);
    const controller = createRequestController();
    try {
      const result = await testConnectionProfile({ profileId: p.id, signal: controller.signal });
      if (result.ok === false) {
        throw new Error(translateApiError(result.errorCode));
      }
      if (!result.data?.success) {
        throw new Error(translateApiError(result.data?.error_code));
      }
      if (!controller.signal.aborted) {
        setMessage({ text: t('settings.connections.testSuccess'), type: 'success' });
      }
    } catch (err) {
      if (!controller.signal.aborted && !isAbortError(err)) {
        setMessage({ text: (err as Error).message, type: 'error' });
      }
    } finally {
      releaseRequestController(controller);
    }
  };

  const providerOptions = useMemo(
    (): { id: ProviderChoiceId; name: string }[] => [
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
    ],
	[localStorageEnabled, oauthProviders.dropbox, oauthProviders.google, oauthProviders.onedrive, oauthProviders.sharepoint, oauthProviders.hidrive, oauthProviders.box]
  );

  return (
    <div className="space-y-6">
      <Card padding={6}>
        <div className="space-y-5">
          <div className="flex items-center gap-2 pb-3 border-b border-[var(--color-border)]">
            <Plug className="w-4 h-4 text-[var(--color-text-secondary)]" />
            <h3 className="font-display font-semibold text-sm text-[var(--color-text-primary)]">{t('settings.connections.title')}</h3>
          </div>
          <p className="text-xs text-[var(--color-text-secondary)] leading-relaxed">
            {t('settings.connections.subtitle')}
          </p>

          {message && <MessageBanner message={message} />}

          <Button
            variant="primary"
            onClick={() => { setEditing(null); setCreating(true); }}
            className="w-full"
          >
            {t('settings.connections.newProfile')}
          </Button>
        </div>
      </Card>

      {/* Profile list */}
      {loading ? (
        <div className="flex justify-center py-8"><LoadingIndicator label={t('common.loading')} /></div>
      ) : profiles.length === 0 ? (
        <Card padding={6}>
          <EmptyState title={t('settings.connections.noProfiles')} isCompact />
        </Card>
      ) : (
        <div className="grid gap-4">
          {profiles.map((p) => {
            const exp = formatExpiry(p.token_expires_at);
            const provName = p.provider === 'onedrive'
              ? 'OneDrive / M365'
              : (providerOptions.find((o) => o.id === p.provider)?.name || p.provider);
            return (
              <Card key={p.id} padding={5}>
                <div className="space-y-3">
                  <div className="flex items-start justify-between gap-3">
                    <div className="min-w-0">
                      <div className="flex items-center gap-2 flex-wrap">
                        <ProviderIcon provider={p.provider} className="w-5 h-5 shrink-0" />
                        <span className="font-display font-semibold text-sm text-[var(--color-text-primary)] truncate">{p.name}</span>
                        <Badge variant="neutral" label={provName} />
                      </div>
                      {p.oauth_user && (
                        <p className="text-xs text-[var(--color-text-secondary)] mt-1 truncate">
                          {t('settings.connections.oauthConnectedAs', { user: p.oauth_user })}
                          {exp !== null && (
                            <span className="text-[var(--color-text-secondary)]">
                              {' · '}
                              {exp < 0 ? t('settings.connections.tokenExpired') : t('settings.connections.tokenExpiresIn', { days: exp })}
                            </span>
                          )}
                        </p>
                      )}
                      {!p.oauth_user && p.username && (
                        <p className="text-xs text-[var(--color-text-secondary)] mt-1 truncate">{p.username}</p>
                      )}
                    </div>
                  </div>

                  <div className="flex flex-wrap gap-2">
                    <Button variant="secondary" size="sm" onClick={() => { setCreating(false); setEditing(p); }}>
                      {t('settings.connections.edit')}
                    </Button>
                    <Button variant="secondary" size="sm" onClick={() => handleTest(p)}>
                      {t('settings.connections.test')}
                    </Button>
                    {isOAuthProvider(p.provider) && (
                      <ReauthorizeButton
                        apiUrl={apiUrl}
                        profile={p}
                        includeOutlook={p.provider === 'onedrive' && hasOutlookPermissions(p.oauth_scopes)}
                        onReauthorized={() => { setMessage({ text: t('settings.connections.updated'), type: 'success' }); loadProfiles(); }}
                        onError={(msg) => setMessage({ text: msg, type: 'error' })}
                      />
                    )}
                    {p.provider === 'onedrive' && !hasOutlookPermissions(p.oauth_scopes) && (
                      <ReauthorizeButton
                        apiUrl={apiUrl}
                        profile={p}
                        includeOutlook
                        label={t('connect.reconnectWithOutlook')}
                        onReauthorized={() => { setMessage({ text: t('settings.connections.updated'), type: 'success' }); loadProfiles(); }}
                        onError={(msg) => setMessage({ text: msg, type: 'error' })}
                      />
                    )}
                    <Button variant="danger" size="sm" onClick={() => handleDelete(p)}>
                      {t('settings.connections.delete')}
                    </Button>
                  </div>
                </div>
              </Card>
            );
          })}
        </div>
      )}

      {(creating || editing) && (
        <ProfileEditor
          apiUrl={apiUrl}
          providerOptions={providerOptions}
          editing={editing}
          onClose={() => { setCreating(false); setEditing(null); }}
          onSaved={() => { setCreating(false); setEditing(null); setMessage({ text: editing ? t('settings.connections.updated') : t('settings.connections.saved'), type: 'success' }); loadProfiles(); }}
          onError={(msg) => setMessage({ text: msg, type: 'error' })}
        />
      )}
    </div>
  );
}

// ReauthorizeButton opens the provider OAuth popup and, on success, writes the
// new refresh token to the existing profile via PUT.
function ReauthorizeButton({ apiUrl, profile, includeOutlook = false, label, onReauthorized, onError }: {
  apiUrl: string; profile: ConnectionProfilePublic;
  includeOutlook?: boolean; label?: string;
  onReauthorized: () => void; onError: (msg: string) => void;
}) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const [busy, setBusy] = useState(false);
  const { openOAuthPopup } = useOAuthPopup(apiUrl);
  const { create: createRequestController, release: releaseRequestController } = useRequestAbortController();

  const openReauth = () => {
    const provider = profile.provider;
    setBusy(true);
    openOAuthPopup(provider, 'connect', {
      onSuccess: (msg) => {
        const refreshToken = msg.refreshToken || '';
        const accessToken = msg.token || '';
        if (!refreshToken || !accessToken) {
          setBusy(false);
          onError(t('settings.connections.testFailed'));
          return;
        }
        const controller = createRequestController();
        updateConnectionProfile({ profileId: profile.id, signal: controller.signal, payload: {
            password: accessToken,
            refresh_token: refreshToken,
            refresh_token_expires_in: msg.expiresIn,
            oauth_user: msg.username || provider,
            ...(msg.scopes !== undefined ? { oauth_scopes: msg.scopes } : {}),
          } })
          .then((result) => {
            if (controller.signal.aborted) return;
            if (result.ok === false) {
              throw new Error(translateApiError(result.errorCode));
            }
            onReauthorized();
          })
          .catch((err) => {
            if (!isAbortError(err)) onError(err instanceof Error ? err.message : t('settings.connections.testFailed'));
          })
          .finally(() => {
            releaseRequestController(controller);
            if (!controller.signal.aborted) setBusy(false);
          });
      },
      onError: (code) => {
        setBusy(false);
        onError(translateApiError(code));
      },
    }, includeOutlook ? { includeOutlook: true } : undefined);
  };

  return (
    <Button variant="secondary" size="sm" onClick={openReauth} loading={busy} disabled={busy}>
      {label ?? t('settings.connections.reauthorize')}
    </Button>
  );
}

// ---------------------------------------------------------------------------
// Profile editor (create + edit)
// ---------------------------------------------------------------------------

interface ProfileEditorProps {
  apiUrl: string;
  providerOptions: { id: ProviderChoiceId; name: string }[];
  editing: ConnectionProfilePublic | null;
  onClose: () => void;
  onSaved: () => void;
  onError: (msg: string) => void;
}

function ProfileEditor({ apiUrl, providerOptions, editing, onClose, onSaved, onError }: ProfileEditorProps) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const nameId = useId();

  const { openOAuthPopup: triggerOAuthPopup } = useOAuthPopup(apiUrl);

  const [name, setName] = useState<string>(() => editing?.name || '');
  const [selectedChoice, setSelectedChoice] = useState<ProviderChoiceId>(() => (editing?.provider as ProviderId) || 'nextcloud');
  const [draft, setDraft] = useState<ConnectionDraft>(() =>
    hydrateConnectionDraft((editing?.provider as ProviderId) || 'nextcloud', editing?.url || '', {
      username: editing?.username || '',
      oauthUser: editing?.oauth_user || '',
      oauthScopes: editing?.oauth_scopes ?? [],
    }),
  );
  const [saving, setSaving] = useState<boolean>(false);
  const { create: createRequestController, release: releaseRequestController } = useRequestAbortController();

  const patchDraft = (patch: Partial<ConnectionDraft>) => {
    setDraft((prev) => ({ ...prev, ...patch }));
  };

  const handleProviderSelect = (newProvider: ProviderId) => {
    setDraft((prev) => ({
      ...prev,
      provider: newProvider,
      ...(newProvider === 'sharepoint' && prev.provider !== 'sharepoint' ? { url: '' } : {}),
      smb: { ...prev.smb, port: prev.smb.port || '445' },
      s3: { ...prev.s3, region: prev.s3.region || 'us-east-1' },
      sftp: { ...prev.sftp, port: prev.sftp.port || '22' },
      ftp: { ...prev.ftp, port: prev.ftp.port || '21' },
    }));
  };

  const openOAuthPopup = (options?: OAuthPopupOptions) => {
    triggerOAuthPopup(draft.provider, 'connect', {
      onSuccess: (msg) => {
        const scopes = msg.scopes ?? [];
        patchDraft({
          oauthUser: msg.username || draft.provider,
          password: msg.token || '',
          refreshToken: msg.refreshToken || '',
          tokenExpiresIn: msg.expiresIn || 0,
          oauthScopes: scopes,
          includeOutlook: hasOutlookPermissions(scopes),
        });
      },
      onError: (code) => {
        onError(translateApiError(code));
      },
    }, options);
  };

  const handleSave = async (e: React.FormEvent) => {
    e.preventDefault();
    const prepared = prepareProfilePayload(draft, name);
    if (prepared.ok === false) {
      onError(t(prepared.messageKey));
      return;
    }

    setSaving(true);
    const controller = createRequestController();
    try {
      const result = editing
        ? await updateConnectionProfile({ profileId: editing.id, payload: prepared.payload, signal: controller.signal, includeUrlAndUsername: true })
        : await createConnectionProfile({ payload: prepared.payload, signal: controller.signal });
      if (controller.signal.aborted) return;
      if (result.ok === false) {
        throw new Error(translateApiError(result.errorCode));
      }
      onSaved();
    } catch (err) {
      if (!isAbortError(err)) onError((err as Error).message);
    } finally {
      releaseRequestController(controller);
      if (!controller.signal.aborted) setSaving(false);
    }
  };

  const inputCls = 'ui-input w-full px-3 py-2 text-sm font-sans';

  return (
    <div
      className="fixed inset-0 z-[var(--layer-dialog)] flex items-center justify-center bg-[var(--color-overlay)] p-4"
      onClick={(event) => { if (event.target === event.currentTarget && !saving) onClose(); }}
    >
      <div role="dialog" aria-modal="true" aria-label={editing ? t('settings.connections.edit') : t('settings.connections.newProfile')} tabIndex={-1} className="w-full max-w-3xl max-h-[90vh]">
        <Card padding={0} elevation="high" className="w-full overflow-hidden">
          <DialogHeader
            title={editing ? t('settings.connections.edit') : t('settings.connections.newProfile')}
            onOpenChange={(open) => {
              if (!open && !saving) onClose();
            }}
            hasDivider
          />
          <div className="p-6 overflow-y-auto max-h-[calc(90vh-4rem)]">
            <form onSubmit={handleSave} className="space-y-4">
              <div className="grid grid-cols-1 md:grid-cols-12 gap-6">
                <div className="md:col-span-6 border-r-0 md:border-r border-[var(--color-border)] md:pr-4">
                  <ProviderSelector<ProviderChoiceId>
                    providers={providerOptions}
                    selectedProvider={selectedChoice}
                    onSelectProvider={(val) => {
                      if (!editing) {
                        setSelectedChoice(val);
                        handleProviderSelect(toBackendProvider(val));
                      }
                    }}
                    label={t('settings.connections.providerLabel')}
                  />
                </div>

                <div className="md:col-span-6 space-y-4">
                  <div className="space-y-1.5">
                    <label htmlFor={nameId} className="ui-field-label">{t('settings.connections.nameLabel')}</label>
                    <input id={nameId} type="text" required value={name} onChange={(e) => setName(e.target.value)} className={inputCls} placeholder={t('connect.profileNamePlaceholder')} />
                  </div>

                  <ProviderFields
                    draft={draft}
                    onChange={patchDraft}
                    idPrefix="profile-editor"
                    providerChoice={selectedChoice}
                    editing={!!editing}
                    editingProfileId={editing?.id}
                    onOpenOAuthPopup={openOAuthPopup}
                  />

                  <div className="flex gap-2 pt-4">
                    <Button type="submit" variant="primary" loading={saving} disabled={saving} className="flex-1">
                      {saving ? t('settings.saving') : (editing ? t('settings.connections.edit') : t('settings.connections.saveProfile'))}
                    </Button>
                    <Button variant="secondary" disabled={saving} onClick={onClose}>{t('common.cancel')}</Button>
                  </div>
                </div>
              </div>
            </form>
          </div>
        </Card>
      </div>
    </div>
  );
}
