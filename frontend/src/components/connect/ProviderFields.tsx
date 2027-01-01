import { type KeyboardEvent } from 'react';
import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';
import { Card } from '@astryxdesign/core/Card';
import {
  ArrowPathIcon as RefreshCw,
  QuestionMarkCircleIcon as HelpCircle,
} from '../icons';
import { Button } from '../Button';
import { isOAuthProvider } from '../../types';
import type { OAuthPopupOptions } from '../../hooks/useOAuthPopup';
import { hasOutlookPermissions } from '../../utils/oauth';
import type { FtpTlsMode, ImapTlsMode } from '../../utils/providerUrls';
import type { ConnectionDraft } from './connectionWorkflow';
import { FixedCredentialsFields as SharedFixedCredentialsFields } from './FixedCredentialsFields';
import { SharePointLibraryPicker } from './SharePointLibraryPicker';

const inputCls = 'ui-input w-full px-3 py-2 text-sm font-sans';
const labelCls = 'block text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest mb-2';
const passwordAutoComplete = (editing: boolean) => (editing ? 'current-password' : 'new-password');

export interface ProviderFieldsProps {
  draft: ConnectionDraft;
  onChange: (patch: Partial<ConnectionDraft>) => void;
  idPrefix: string;
  providerChoice?: string;
  editing?: boolean;
  editingProfileId?: string;
  gmailOAuthEnabled?: boolean;
  onOpenOAuthPopup: (options?: OAuthPopupOptions) => void;
  onToggleHelp?: () => void;
}

interface InternalFieldsProps {
  draft: ConnectionDraft;
  onChange: (patch: Partial<ConnectionDraft>) => void;
  idPrefix: string;
  providerChoice?: string;
  editing: boolean;
  editingProfileId?: string;
  gmailOAuthEnabled: boolean;
  onOpenOAuthPopup: (options?: OAuthPopupOptions) => void;
  onToggleHelp?: () => void;
}

const fieldId = (idPrefix: string, suffix: string) => `${idPrefix}-${suffix}`;

export function ProviderFields({
  draft,
  onChange,
  idPrefix,
  providerChoice,
  editing = false,
  editingProfileId,
  gmailOAuthEnabled = false,
  onOpenOAuthPopup,
  onToggleHelp,
}: ProviderFieldsProps) {
  const { provider } = draft;
  const props: InternalFieldsProps = {
    draft,
    onChange,
    idPrefix,
    providerChoice,
    editing,
    editingProfileId,
    gmailOAuthEnabled,
    onOpenOAuthPopup,
    onToggleHelp,
  };

  if (provider === 'local') {
    return <LocalFields />;
  }
  if (provider === 'gmail') {
    return <GmailFields {...props} />;
  }
  if (isOAuthProvider(provider)) {
    return <OAuthFields {...props} />;
  }
  if (provider === 'smb') {
    return <SmbFields {...props} />;
  }
  if (provider === 's3') {
    return <S3Fields {...props} />;
  }
  if (provider === 'sftp') {
    return <SftpFields {...props} />;
  }
  if (provider === 'ftp') {
    return <FtpFields {...props} />;
  }
  if (provider === 'imap') {
    return <ImapFields {...props} />;
  }
  if (provider === 'immich') {
    return <ImmichFields {...props} />;
  }
  if (provider === 'magentacloud' || provider === 'koofr') {
    return (
      <SharedFixedCredentialsFields
        provider={provider}
        editing={editing}
        username={draft.username}
        password={draft.password}
        onUsernameChange={(username) => onChange({ username })}
        onPasswordChange={(password) => onChange({ password })}
        usernameId={fieldId(idPrefix, 'username')}
        passwordId={fieldId(idPrefix, 'password')}
        inputClassName={inputCls}
        labelClassName={labelCls}
        fieldClassName="space-y-1.5"
      />
    );
  }
  if (provider === 'mega') {
    return <MegaFields {...props} />;
  }
  return <NextcloudWebdavFields {...props} />;
}

function LocalFields() {
  const { t } = useTranslation();
  return <Banner status="info" title={t('connect.localInfo')} />;
}

function OAuthFields({ draft, providerChoice, editing, editingProfileId, onChange, onOpenOAuthPopup, idPrefix }: InternalFieldsProps) {
  const { t } = useTranslation();
  const { provider, oauthUser, refreshToken, password, oauthScopes, includeOutlook } = draft;
  const isMicrosoft365 = provider === 'onedrive' && providerChoice === 'microsoft365';
  const providerName = isMicrosoft365
    ? 'Microsoft 365'
    : t(`connect.providerName.${provider}`, { defaultValue: provider });
  const connectLabel = isMicrosoft365
    ? t('connect.microsoft365Connect')
    : t(`connect.${provider}Connect`, {
        defaultValue: t('connect.oauthConnection', { provider: providerName }),
      });
  const connected = Boolean(refreshToken || oauthUser || password);
  const isOneDrive = provider === 'onedrive';
  const isSharePoint = provider === 'sharepoint';
  const showOutlookReconnect = isOneDrive && connected && !hasOutlookPermissions(oauthScopes);

  return (
    <div className="space-y-3">
      <p className={labelCls}>{connectLabel}</p>
      {connected ? (
        <div className="space-y-2.5">
          <Card variant="green" padding={4}>
            <div className="flex items-center justify-between gap-2">
              <div className="truncate pr-2">
                <p className="font-semibold text-xs text-[var(--color-text-success)]">
                  {t('settings.connections.oauthConnectedAs', { user: oauthUser || provider })}
                </p>
              </div>
              <Button
                variant="secondary"
                size="sm"
                onClick={() => onChange({
                  password: '',
                  refreshToken: '',
                  tokenExpiresIn: 0,
                  oauthUser: '',
                  oauthScopes: [],
                  ...(isSharePoint ? { url: '' } : {}),
                })}
              >
                {t('connect.disconnect')}
              </Button>
            </div>
          </Card>
          {showOutlookReconnect && (
            <Button
              variant="secondary"
              size="sm"
              onClick={() => onOpenOAuthPopup({ includeOutlook: true })}
              className="w-full"
            >
              <RefreshCw className="w-3.5 h-3.5" />
              {t('connect.reconnectWithOutlook')}
            </Button>
          )}
          {isSharePoint && (
            <SharePointLibraryPicker
              idPrefix={idPrefix}
              accessToken={password}
              profileId={editingProfileId}
              selectedUrl={draft.url}
              onSelectUrl={(url) => onChange({ url })}
            />
          )}
        </div>
      ) : (
        <>
          {isOneDrive && (
            <label
              htmlFor={fieldId(idPrefix, 'outlook-opt-in')}
              className="flex items-start gap-2.5 rounded-md border border-[var(--color-border)] bg-[var(--color-bg-tertiary)] p-3 cursor-pointer"
            >
              <input
                id={fieldId(idPrefix, 'outlook-opt-in')}
                type="checkbox"
                checked={includeOutlook}
                onChange={(e) => onChange({ includeOutlook: e.target.checked })}
                className="mt-0.5 h-4 w-4 accent-[var(--color-bg-inverse)] cursor-pointer"
              />
              <span className="space-y-0.5">
                <span className="block text-xs font-semibold text-[var(--color-text-primary)] font-sans">
                  {t('connect.outlookOptIn')}
                </span>
                <span className="block text-[10px] text-[var(--color-text-muted)] font-sans leading-relaxed">
                  {t('connect.outlookOptInHint')}
                </span>
              </span>
            </label>
          )}
          <Button
            variant="primary"
            onClick={() => onOpenOAuthPopup(isOneDrive && includeOutlook ? { includeOutlook: true } : undefined)}
            className="w-full"
          >
            <RefreshCw className="w-4 h-4" />
            {t('connect.oauthConnect', { provider: providerName })}
          </Button>
        </>
      )}
      {editing && !refreshToken && (
        <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('settings.connections.reauthorizeHint')}</p>
      )}
    </div>
  );
}

function SmbFields({ draft, editing, onChange, idPrefix }: InternalFieldsProps) {
  const { t } = useTranslation();
  const { smb, username, password } = draft;
  const updateSmb = (patch: Partial<ConnectionDraft['smb']>) => onChange({ smb: { ...smb, ...patch } });

  return (
    <>
      <div className="grid grid-cols-1 gap-4 sm:grid-cols-3">
        <div className="space-y-1.5 sm:col-span-2">
          <label htmlFor={fieldId(idPrefix, 'smb-host')} className={labelCls}>{t('connect.serverHost')}</label>
          <input id={fieldId(idPrefix, 'smb-host')} type="text" required value={smb.host} onChange={(e) => updateSmb({ host: e.target.value })} className={inputCls} placeholder="192.168.1.10" />
        </div>
        <div className="space-y-1.5">
          <label htmlFor={fieldId(idPrefix, 'smb-port')} className={labelCls}>{t('connect.port')}</label>
          <input id={fieldId(idPrefix, 'smb-port')} type="number" min="1" max="65535" step="1" inputMode="numeric" required value={smb.port} onChange={(e) => updateSmb({ port: e.target.value })} className={inputCls} placeholder="445" />
        </div>
      </div>

      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
        <div className="space-y-1.5">
          <label htmlFor={fieldId(idPrefix, 'smb-share')} className={labelCls}>{t('connect.share')}</label>
          <input id={fieldId(idPrefix, 'smb-share')} type="text" required value={smb.share} onChange={(e) => updateSmb({ share: e.target.value })} className={inputCls} placeholder={t('connect.sharePlaceholder')} />
        </div>
        <div className="space-y-1.5">
          <label htmlFor={fieldId(idPrefix, 'smb-domain')} className={labelCls}>{t('connect.domain')}</label>
          <input id={fieldId(idPrefix, 'smb-domain')} type="text" value={smb.domain} onChange={(e) => updateSmb({ domain: e.target.value })} className={inputCls} placeholder="WORKGROUP" />
        </div>
      </div>

      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'username')} className={labelCls}>{t('connect.username')}</label>
        <input id={fieldId(idPrefix, 'username')} type="text" autoComplete="username" required value={username} onChange={(e) => onChange({ username: e.target.value })} className={inputCls} placeholder={t('connect.usernamePlaceholder')} />
      </div>

      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'password')} className={labelCls}>{t('settings.connections.passwordLabel')}</label>
        <input
          id={fieldId(idPrefix, 'password')}
          type="password"
          value={password}
          onChange={(e) => onChange({ password: e.target.value })}
          className={inputCls}
          autoComplete={passwordAutoComplete(editing)}
          placeholder={editing ? `•••• (${t('settings.smtpPasswordUnchanged')})` : t('connect.password')}
          required={!editing}
        />
        {editing && <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('settings.connections.saveProfileHint')}</p>}
      </div>
    </>
  );
}

function S3Fields({ draft, editing, onChange, idPrefix }: InternalFieldsProps) {
  const { t } = useTranslation();
  const { s3, username, password } = draft;
  const updateS3 = (patch: Partial<ConnectionDraft['s3']>) => onChange({ s3: { ...s3, ...patch } });

  return (
    <>
      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
        <div className="space-y-1.5">
          <label htmlFor={fieldId(idPrefix, 's3-bucket')} className={labelCls}>{t('connect.s3Bucket')}</label>
          <input id={fieldId(idPrefix, 's3-bucket')} type="text" required value={s3.bucket} onChange={(e) => updateS3({ bucket: e.target.value })} className={inputCls} placeholder={t('connect.bucketPlaceholder')} />
        </div>
        <div className="space-y-1.5">
          <label htmlFor={fieldId(idPrefix, 's3-region')} className={labelCls}>{t('connect.s3Region')}</label>
          <input id={fieldId(idPrefix, 's3-region')} type="text" required value={s3.region} onChange={(e) => updateS3({ region: e.target.value })} className={inputCls} placeholder="us-east-1" />
        </div>
      </div>

      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 's3-endpoint')} className={labelCls}>{t('connect.s3Endpoint')}</label>
        <input id={fieldId(idPrefix, 's3-endpoint')} type="url" value={s3.endpoint} onChange={(e) => updateS3({ endpoint: e.target.value })} className={inputCls} placeholder={t('connect.s3EndpointPlaceholder')} />
      </div>

      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'username')} className={labelCls}>{t('connect.accessKey')}</label>
        <input id={fieldId(idPrefix, 'username')} type="text" autoComplete="off" required value={username} onChange={(e) => onChange({ username: e.target.value })} className={inputCls} placeholder="AKIAIOSFODNN7EXAMPLE" />
      </div>

      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'password')} className={labelCls}>{t('connect.secretKey')}</label>
        <input
          id={fieldId(idPrefix, 'password')}
          type="password"
          value={password}
          onChange={(e) => onChange({ password: e.target.value })}
          className={inputCls}
          autoComplete="off"
          placeholder={editing ? `•••• (${t('settings.smtpPasswordUnchanged')})` : 'wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY'}
          required={!editing}
        />
        {editing && <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('settings.connections.saveProfileHint')}</p>}
      </div>
    </>
  );
}

function SftpFields({ draft, editing, onChange, idPrefix }: InternalFieldsProps) {
  const { t } = useTranslation();
  const { sftp, username, password } = draft;
  const updateSftp = (patch: Partial<ConnectionDraft['sftp']>) => onChange({ sftp: { ...sftp, ...patch } });

  const handleAuthModeKeyDown = (event: KeyboardEvent<HTMLButtonElement>) => {
    if (!['ArrowLeft', 'ArrowRight', 'ArrowUp', 'ArrowDown', 'Home', 'End'].includes(event.key)) return;

    event.preventDefault();
    const nextMode = event.key === 'ArrowLeft' || event.key === 'ArrowUp' || event.key === 'Home'
      ? 'password'
      : 'key';
    updateSftp({ authMode: nextMode });
    const buttons = event.currentTarget.parentElement?.querySelectorAll<HTMLButtonElement>('[role="radio"]');
    buttons?.[nextMode === 'password' ? 0 : 1]?.focus();
  };

  return (
    <>
      <div className="grid grid-cols-1 gap-4 sm:grid-cols-3">
        <div className="space-y-1.5 sm:col-span-2">
          <label htmlFor={fieldId(idPrefix, 'sftp-host')} className={labelCls}>{t('connect.serverHost')}</label>
          <input id={fieldId(idPrefix, 'sftp-host')} type="text" required value={sftp.host} onChange={(e) => updateSftp({ host: e.target.value })} className={inputCls} placeholder="192.168.1.10" />
        </div>
        <div className="space-y-1.5">
          <label htmlFor={fieldId(idPrefix, 'sftp-port')} className={labelCls}>{t('connect.port')}</label>
          <input id={fieldId(idPrefix, 'sftp-port')} type="number" min="1" max="65535" step="1" inputMode="numeric" required value={sftp.port} onChange={(e) => updateSftp({ port: e.target.value })} className={inputCls} placeholder="22" />
        </div>
      </div>

      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'sftp-hostkey')} className={labelCls}>{t('connect.sftpHostKey')}</label>
        <input id={fieldId(idPrefix, 'sftp-hostkey')} type="text" autoComplete="off" required value={sftp.hostKey} onChange={(e) => updateSftp({ hostKey: e.target.value })} className={inputCls} placeholder="SHA256:..." />
        <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('connect.sftpHostKeyHint')}</p>
      </div>

      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'username')} className={labelCls}>{t('connect.username')}</label>
        <input id={fieldId(idPrefix, 'username')} type="text" autoComplete="username" required value={username} onChange={(e) => onChange({ username: e.target.value })} className={inputCls} placeholder="root" />
      </div>

      <fieldset className="space-y-1.5">
        <legend className={labelCls}>{t('connect.auth')}</legend>
        <div className="flex gap-2">
          <button
            type="button"
            onClick={() => updateSftp({ authMode: 'password' })}
            onKeyDown={handleAuthModeKeyDown}
            role="radio"
            aria-checked={sftp.authMode === 'password'}
            tabIndex={sftp.authMode === 'password' ? 0 : -1}
            className={`flex-1 py-1.5 px-3 text-xs font-medium rounded-[var(--radius-element)] border cursor-pointer transition-colors ${
              sftp.authMode === 'password'
                ? 'bg-[var(--color-background-inverted)] text-[var(--color-on-accent)] border-transparent'
                : 'bg-[var(--color-background-surface)] text-[var(--color-text-secondary)] border-[var(--color-border)] hover:bg-[var(--color-overlay-hover)]'
            }`}
          >
            {t('connect.authPassword')}
          </button>
          <button
            type="button"
            onClick={() => updateSftp({ authMode: 'key' })}
            onKeyDown={handleAuthModeKeyDown}
            role="radio"
            aria-checked={sftp.authMode === 'key'}
            tabIndex={sftp.authMode === 'key' ? 0 : -1}
            className={`flex-1 py-1.5 px-3 text-xs font-medium rounded-[var(--radius-element)] border cursor-pointer transition-colors ${
              sftp.authMode === 'key'
                ? 'bg-[var(--color-background-inverted)] text-[var(--color-on-accent)] border-transparent'
                : 'bg-[var(--color-background-surface)] text-[var(--color-text-secondary)] border-[var(--color-border)] hover:bg-[var(--color-overlay-hover)]'
            }`}
          >
            {t('connect.sshKey')}
          </button>
        </div>
      </fieldset>

      {sftp.authMode === 'password' ? (
        <div className="space-y-1.5">
          <label htmlFor={fieldId(idPrefix, 'password')} className={labelCls}>{t('connect.password')}</label>
          <input
            id={fieldId(idPrefix, 'password')}
            type="password"
            value={password}
            onChange={(e) => onChange({ password: e.target.value })}
            className={inputCls}
            autoComplete={passwordAutoComplete(editing)}
            placeholder={editing ? `•••• (${t('settings.smtpPasswordUnchanged')})` : t('connect.password')}
            required={!editing}
          />
          {editing && <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('settings.connections.saveProfileHint')}</p>}
        </div>
      ) : (
        <div className="space-y-1.5">
          <label htmlFor={fieldId(idPrefix, 'sftp-privatekey')} className={labelCls}>{t('connect.sshKeyPem')}</label>
          <textarea
            id={fieldId(idPrefix, 'sftp-privatekey')}
            value={sftp.privateKey}
            onChange={(e) => updateSftp({ privateKey: e.target.value })}
            rows={4}
            className={`${inputCls} resize-none`}
            autoComplete="off"
            placeholder="-----BEGIN OPENSSH PRIVATE KEY-----&#10;...&#10;-----END OPENSSH PRIVATE KEY-----"
            required={!editing}
          />
          {editing && <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('settings.connections.saveProfileHint')}</p>}
        </div>
      )}
    </>
  );
}

function FtpFields({ draft, editing, onChange, idPrefix }: InternalFieldsProps) {
  const { t } = useTranslation();
  const { ftp, username, password } = draft;
  const updateFtp = (patch: Partial<ConnectionDraft['ftp']>) => onChange({ ftp: { ...ftp, ...patch } });

  const selectTlsMode = (tlsMode: FtpTlsMode) => {
    updateFtp({ tlsMode, port: tlsMode === 'explicit' ? '21' : '990' });
  };

  return (
    <>
      <div className="grid grid-cols-1 gap-4 sm:grid-cols-3">
        <div className="space-y-1.5 sm:col-span-2">
          <label htmlFor={fieldId(idPrefix, 'ftp-host')} className={labelCls}>{t('connect.serverHost')}</label>
          <input id={fieldId(idPrefix, 'ftp-host')} type="text" required value={ftp.host} onChange={(e) => updateFtp({ host: e.target.value })} className={inputCls} placeholder="ftp.example.com" />
        </div>
        <div className="space-y-1.5">
          <label htmlFor={fieldId(idPrefix, 'ftp-port')} className={labelCls}>{t('connect.port')}</label>
          <input id={fieldId(idPrefix, 'ftp-port')} type="number" min="1" max="65535" step="1" inputMode="numeric" required value={ftp.port} onChange={(e) => updateFtp({ port: e.target.value })} className={inputCls} placeholder={ftp.tlsMode === 'explicit' ? '21' : '990'} />
        </div>
      </div>
      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'ftp-tls-mode')} className={labelCls}>{t('connect.ftpsMode')}</label>
        <select id={fieldId(idPrefix, 'ftp-tls-mode')} value={ftp.tlsMode} onChange={(e) => selectTlsMode(e.target.value as FtpTlsMode)} className={inputCls}>
          <option value="explicit">{t('connect.ftpsExplicit')}</option>
          <option value="implicit">{t('connect.ftpsImplicit')}</option>
        </select>
        <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('connect.ftpsHint')}</p>
      </div>
      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'username')} className={labelCls}>{t('connect.username')}</label>
        <input id={fieldId(idPrefix, 'username')} type="text" autoComplete="username" required value={username} onChange={(e) => onChange({ username: e.target.value })} className={inputCls} placeholder={t('connect.usernamePlaceholder')} />
      </div>
      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'password')} className={labelCls}>{t('connect.password')}</label>
        <input id={fieldId(idPrefix, 'password')} type="password" autoComplete={passwordAutoComplete(editing)} value={password} onChange={(e) => onChange({ password: e.target.value })} className={inputCls} placeholder={editing ? `•••• (${t('settings.smtpPasswordUnchanged')})` : t('connect.password')} required={!editing} />
        {editing && <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('settings.connections.saveProfileHint')}</p>}
      </div>
    </>
  );
}

function ImapFields({ draft, editing, onChange, idPrefix }: InternalFieldsProps) {
  const { t } = useTranslation();
  const { imap, username, password } = draft;
  const updateImap = (patch: Partial<ConnectionDraft['imap']>) => onChange({ imap: { ...imap, ...patch } });

  const selectTlsMode = (tlsMode: ImapTlsMode) => {
    updateImap({ tlsMode, port: tlsMode === 'implicit' ? '993' : '143' });
  };

  return (
    <>
      <div className="grid grid-cols-1 gap-4 sm:grid-cols-3">
        <div className="space-y-1.5 sm:col-span-2">
          <label htmlFor={fieldId(idPrefix, 'imap-host')} className={labelCls}>{t('connect.serverHost')}</label>
          <input id={fieldId(idPrefix, 'imap-host')} type="text" required value={imap.host} onChange={(e) => updateImap({ host: e.target.value })} className={inputCls} placeholder="imap.example.com" />
        </div>
        <div className="space-y-1.5">
          <label htmlFor={fieldId(idPrefix, 'imap-port')} className={labelCls}>{t('connect.port')}</label>
          <input id={fieldId(idPrefix, 'imap-port')} type="number" min="1" max="65535" step="1" inputMode="numeric" required value={imap.port} onChange={(e) => updateImap({ port: e.target.value })} className={inputCls} placeholder={imap.tlsMode === 'implicit' ? '993' : '143'} />
        </div>
      </div>
      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'imap-tls-mode')} className={labelCls}>{t('connect.imapTlsMode')}</label>
        <select id={fieldId(idPrefix, 'imap-tls-mode')} value={imap.tlsMode} onChange={(e) => selectTlsMode(e.target.value as ImapTlsMode)} className={inputCls}>
          <option value="implicit">{t('connect.imapImplicitTls')}</option>
          <option value="starttls">{t('connect.imapStartTls')}</option>
        </select>
        <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('connect.imapTlsHint')}</p>
      </div>
      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'username')} className={labelCls}>{t('connect.username')}</label>
        <input id={fieldId(idPrefix, 'username')} type="text" autoComplete="username" required value={username} onChange={(e) => onChange({ username: e.target.value })} className={inputCls} placeholder={t('connect.imapUsernamePlaceholder')} />
      </div>
      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'password')} className={labelCls}>{t('connect.imapPassword')}</label>
        <input id={fieldId(idPrefix, 'password')} type="password" autoComplete={passwordAutoComplete(editing)} value={password} onChange={(e) => onChange({ password: e.target.value })} className={inputCls} placeholder={editing ? `•••• (${t('settings.smtpPasswordUnchanged')})` : t('connect.imapPasswordPlaceholder')} required={!editing} />
        {editing && <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('settings.connections.saveProfileHint')}</p>}
      </div>
    </>
  );
}

function GmailFields(props: InternalFieldsProps) {
  const { t } = useTranslation();
  const { draft, editing, gmailOAuthEnabled, onChange, idPrefix } = props;
  const effectiveMode = gmailOAuthEnabled ? draft.gmailAuthMode : 'app_password';

  const selectAuthMode = (mode: 'oauth' | 'app_password') => {
    onChange({
      gmailAuthMode: mode,
      url: mode === 'oauth' ? 'oauth://gmail' : 'imaps://imap.gmail.com:993',
      password: '',
      refreshToken: '',
      tokenExpiresIn: 0,
      oauthUser: '',
      oauthScopes: [],
    });
  };

  const handleAuthModeKeyDown = (event: KeyboardEvent<HTMLButtonElement>) => {
    if (!['ArrowLeft', 'ArrowRight', 'ArrowUp', 'ArrowDown', 'Home', 'End'].includes(event.key)) return;
    event.preventDefault();
    const nextMode = event.key === 'ArrowLeft' || event.key === 'ArrowUp' || event.key === 'Home'
      ? 'oauth'
      : 'app_password';
    selectAuthMode(nextMode);
    const buttons = event.currentTarget.parentElement?.querySelectorAll<HTMLButtonElement>('[role="radio"]');
    buttons?.[nextMode === 'oauth' ? 0 : 1]?.focus();
  };

  return (
    <>
      {gmailOAuthEnabled && (
        <fieldset className="space-y-1.5">
          <legend className={labelCls}>{t('connect.gmailAuthMethod')}</legend>
          <div className="flex gap-2" role="radiogroup" aria-label={t('connect.gmailAuthMethod')}>
            <button
              type="button"
              onClick={() => selectAuthMode('oauth')}
              onKeyDown={handleAuthModeKeyDown}
              role="radio"
              aria-checked={effectiveMode === 'oauth'}
              tabIndex={effectiveMode === 'oauth' ? 0 : -1}
              className={`flex-1 py-1.5 px-3 text-xs font-medium rounded-[var(--radius-element)] border cursor-pointer transition-colors ${
                effectiveMode === 'oauth'
                  ? 'bg-[var(--color-background-inverted)] text-[var(--color-on-accent)] border-transparent'
                  : 'bg-[var(--color-background-surface)] text-[var(--color-text-secondary)] border-[var(--color-border)] hover:bg-[var(--color-overlay-hover)]'
              }`}
            >
              {t('connect.gmailAuthOAuth')}
            </button>
            <button
              type="button"
              onClick={() => selectAuthMode('app_password')}
              onKeyDown={handleAuthModeKeyDown}
              role="radio"
              aria-checked={effectiveMode === 'app_password'}
              tabIndex={effectiveMode === 'app_password' ? 0 : -1}
              className={`flex-1 py-1.5 px-3 text-xs font-medium rounded-[var(--radius-element)] border cursor-pointer transition-colors ${
                effectiveMode === 'app_password'
                  ? 'bg-[var(--color-background-inverted)] text-[var(--color-on-accent)] border-transparent'
                  : 'bg-[var(--color-background-surface)] text-[var(--color-text-secondary)] border-[var(--color-border)] hover:bg-[var(--color-overlay-hover)]'
              }`}
            >
              {t('connect.gmailAuthAppPassword')}
            </button>
          </div>
        </fieldset>
      )}

      {effectiveMode === 'oauth' ? (
        <OAuthFields {...props} />
      ) : (
        <>
          <div className="space-y-1.5">
            <label htmlFor={fieldId(idPrefix, 'username')} className={labelCls}>{t('connect.gmailEmail')}</label>
            <input
              id={fieldId(idPrefix, 'username')}
              type="email"
              autoComplete="username"
              required
              value={draft.username}
              onChange={(e) => onChange({ username: e.target.value })}
              className={inputCls}
              placeholder="name@gmail.com"
            />
          </div>
          <div className="space-y-1.5">
            <label htmlFor={fieldId(idPrefix, 'password')} className={labelCls}>{t('connect.gmailAppPassword')}</label>
            <input
              id={fieldId(idPrefix, 'password')}
              type="password"
              autoComplete={passwordAutoComplete(editing)}
              value={draft.password}
              onChange={(e) => onChange({ password: e.target.value })}
              className={inputCls}
              placeholder={editing ? `•••• (${t('settings.smtpPasswordUnchanged')})` : t('connect.gmailAppPasswordPlaceholder')}
              required={!editing}
            />
            {editing && <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('settings.connections.saveProfileHint')}</p>}
          </div>
        </>
      )}

      <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('connect.gmailFixedHostHint')}</p>
    </>
  );
}

function ImmichFields({ draft, editing, onChange, idPrefix }: InternalFieldsProps) {
  const { t } = useTranslation();
  return (
    <>
      <Banner status="info" title={t('connect.immichPermissionHint')} />
      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'url')} className={labelCls}>{t('connect.immichUrl')}</label>
        <input id={fieldId(idPrefix, 'url')} type="url" required value={draft.url} onChange={(e) => onChange({ url: e.target.value })} className={inputCls} placeholder={t('connect.immichUrlPlaceholder')} />
      </div>
      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'password')} className={labelCls}>{t('connect.immichApiKey')}</label>
        <input
          id={fieldId(idPrefix, 'password')}
          type="password"
          value={draft.password}
          onChange={(e) => onChange({ password: e.target.value })}
          className={inputCls}
          autoComplete="off"
          placeholder={editing ? `•••• (${t('settings.smtpPasswordUnchanged')})` : t('connect.immichApiKeyPlaceholder')}
          required={!editing}
        />
        {editing && <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('settings.connections.saveProfileHint')}</p>}
      </div>
    </>
  );
}

function MegaFields({ draft, editing, onChange, idPrefix }: InternalFieldsProps) {
  const { t } = useTranslation();
  return (
    <>
      <Banner status="info" title={t('connect.megaInfo')} />
      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'username')} className={labelCls}>{t('connect.megaEmail')}</label>
        <input id={fieldId(idPrefix, 'username')} type="email" autoComplete="username" required value={draft.username} onChange={(e) => onChange({ username: e.target.value })} className={inputCls} placeholder="name@example.com" />
      </div>
      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'password')} className={labelCls}>{t('connect.password')}</label>
        <input
          id={fieldId(idPrefix, 'password')}
          type="password"
          autoComplete={passwordAutoComplete(editing)}
          required={!editing}
          value={draft.password}
          onChange={(e) => onChange({ password: e.target.value })}
          className={inputCls}
          placeholder={editing ? `•••• (${t('settings.smtpPasswordUnchanged')})` : t('connect.password')}
        />
        {editing && <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('settings.connections.saveProfileHint')}</p>}
      </div>
    </>
  );
}

const urlLabelKeys: Record<string, string> = {
  opencloud: 'connect.opencloudUrl',
  nextcloud: 'connect.nextcloudUrl',
  seafile: 'connect.seafileUrl',
};

const urlPlaceholderKeys: Record<string, string> = {
  opencloud: 'connect.opencloudUrlPlaceholder',
  nextcloud: 'connect.nextcloudUrlPlaceholder',
  seafile: 'connect.seafileUrlPlaceholder',
};

function NextcloudWebdavFields({ draft, editing, onChange, idPrefix, onToggleHelp }: InternalFieldsProps) {
  const { t } = useTranslation();
  const { provider, url, username, password } = draft;
  return (
    <>
      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'url')} className={labelCls}>
          {t(urlLabelKeys[provider] ?? 'connect.webdavUrl')}
        </label>
        <input
          id={fieldId(idPrefix, 'url')}
          type="url"
          required
          value={url}
          onChange={(e) => onChange({ url: e.target.value })}
          className={inputCls}
          placeholder={t(urlPlaceholderKeys[provider] ?? 'connect.webdavUrlPlaceholder')}
        />
      </div>
      <div className="space-y-1.5">
        <label htmlFor={fieldId(idPrefix, 'username')} className={labelCls}>{t('connect.username')}</label>
        <input id={fieldId(idPrefix, 'username')} type="text" autoComplete="username" required={provider !== 'seafile'} value={username} onChange={(e) => onChange({ username: e.target.value })} className={inputCls} placeholder={t('connect.usernamePlaceholder')} />
      </div>
      <div className="space-y-1.5">
        <div className="flex justify-between items-center mb-2">
          <label htmlFor={fieldId(idPrefix, 'password')} className="block text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest">
            {provider === 'nextcloud' ? t('connect.appPasswordLabel') : t('connect.password')}
          </label>
          {onToggleHelp && (
            <button
              type="button"
              onClick={onToggleHelp}
              className="text-[10px] text-[var(--color-text-link)] hover:underline font-bold uppercase tracking-wider flex items-center gap-1 cursor-pointer"
            >
              <HelpCircle className="w-3.5 h-3.5" /> {t('connect.helpGuide')}
            </button>
          )}
        </div>
        <input
          id={fieldId(idPrefix, 'password')}
          type="password"
          value={password}
          onChange={(e) => onChange({ password: e.target.value })}
          className={inputCls}
          autoComplete={passwordAutoComplete(editing)}
          placeholder={editing ? `•••• (${t('settings.smtpPasswordUnchanged')})` : (provider === 'nextcloud' ? '•••• •••• •••• ••••' : t('connect.password'))}
          required={!editing}
        />
        {editing && <p className="text-[10px] text-[var(--color-text-muted)] font-sans">{t('settings.connections.saveProfileHint')}</p>}
      </div>
    </>
  );
}
