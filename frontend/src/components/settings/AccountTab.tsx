import React, { useState, useEffect } from 'react';
import { useTranslation } from 'react-i18next';
import {
  EnvelopeIcon as Mail,
  EyeIcon as Eye,
  EyeSlashIcon as EyeOff,
  LockClosedIcon as Lock,
  ShieldCheckIcon as ShieldCheck,
  TrashIcon as Trash2,
  ArrowUpTrayIcon as Upload,
  UserIcon as User,
} from '../icons';
import { AvatarCropper } from '../AvatarCropper';
import { useConfirm } from '../../contexts/useConfirm';
import { useApiError } from '../../utils/apiError';
import { apiErrorMessage, type ApiJsonResult } from '../../utils/apiClient';
import {
  changePassword,
  deleteAvatar,
  disableTwoFactor,
  enableTwoFactor,
  getEmailChangeAvailability,
  getTwoFactorStatus,
  requestEmailChange,
  setupTwoFactor,
  updateCurrentUserProfile,
  uploadAvatar,
} from '../../api/auth';
import { safeAvatarUrl } from '../../utils/avatar';
import { MessageBanner, type MessageState } from '../MessageBanner';
import {
  cardCls,
  inputCls,
  primaryBtnCls,
  sectionTitleCls,
  type SettingsUser,
} from './shared';

interface AccountTabProps {
  user: SettingsUser | null;
  onUpdateUser: (updatedUser: Partial<SettingsUser>) => void;
}

export function AccountTab({ user, onUpdateUser }: AccountTabProps) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const confirm = useConfirm();
  const userAvatar = safeAvatarUrl(user?.avatar);

  const requireResult = <T,>(result: ApiJsonResult<T>): T => {
    if (result.ok === false) {
      throw new Error(translateApiError(result.errorCode));
    }
    return result.data;
  };

  // Display name state
  const [displayName, setDisplayName] = useState<string>(user?.display_name || '');
  const [profileLoading, setProfileLoading] = useState<boolean>(false);
  const [profileMessage, setProfileMessage] = useState<MessageState>(null);

  // Avatar crop/upload state
  const [selectedFile, setSelectedFile] = useState<File | null>(null);
  const [showCropper, setShowCropper] = useState<boolean>(false);
  const [avatarLoading, setAvatarLoading] = useState<boolean>(false);
  const [avatarMessage, setAvatarMessage] = useState<MessageState>(null);

  // Password state
  const [currentPassword, setCurrentPassword] = useState<string>('');
  const [newPassword, setNewPassword] = useState<string>('');
  const [confirmPassword, setConfirmPassword] = useState<string>('');
  const [showCurrentPassword, setShowCurrentPassword] = useState<boolean>(false);
  const [showNewPassword, setShowNewPassword] = useState<boolean>(false);
  const [showConfirmPassword, setShowConfirmPassword] = useState<boolean>(false);
  const [passwordLoading, setPasswordLoading] = useState<boolean>(false);
  const [passwordMessage, setPasswordMessage] = useState<MessageState>(null);

  // Email change state
  const [emailChangeAvailable, setEmailChangeAvailable] = useState<boolean | null>(null);
  const [newEmail, setNewEmail] = useState<string>('');
  const [emailChangeLoading, setEmailChangeLoading] = useState<boolean>(false);
  const [emailChangeMessage, setEmailChangeMessage] = useState<MessageState>(null);

  // 2FA state
  const [totpEnabled, setTotpEnabled] = useState<boolean>(false);
  const [totpStatusLoading, setTotpStatusLoading] = useState<boolean>(true);
  const [setupData, setSetupData] = useState<{ otpauth_uri: string; qr_png: string; secret: string } | null>(null);
  const [setupLoading, setSetupLoading] = useState<boolean>(false);
  const [enableCode, setEnableCode] = useState<string>('');
  const [enableLoading, setEnableLoading] = useState<boolean>(false);
  const [backupCodes, setBackupCodes] = useState<string[]>([]);
  const [disableCode, setDisableCode] = useState<string>('');
  const [disableLoading, setDisableLoading] = useState<boolean>(false);
  const [totpMessage, setTotpMessage] = useState<MessageState>(null);

  // Fetch 2FA status on mount
  useEffect(() => {
    let cancelled = false;
    void getTwoFactorStatus()
      .then((result) => {
        if (!cancelled) setTotpEnabled(result.ok ? Boolean(result.data.totp_enabled) : false);
      })
      .finally(() => {
        if (!cancelled) setTotpStatusLoading(false);
      });
    return () => { cancelled = true; };
  }, []);

  // Fetch whether the system mail service allows email changes
  useEffect(() => {
    let cancelled = false;
    void getEmailChangeAvailability()
      .then((result) => {
        if (!cancelled) setEmailChangeAvailable(result.ok ? Boolean(result.data.available) : false);
      });
    return () => { cancelled = true; };
  }, []);

  const handle2FASetup = async () => {
    setTotpMessage(null);
    setSetupLoading(true);
    try {
      const data = requireResult(await setupTwoFactor());
      setSetupData(data);
      setBackupCodes([]);
    } catch (err) {
      setTotpMessage({ text: (err as Error).message, type: 'error' });
    } finally {
      setSetupLoading(false);
    }
  };

  const handle2FAEnable = async (e: React.FormEvent) => {
    e.preventDefault();
    setTotpMessage(null);
    const code = enableCode.trim();
    if (!code) {
      setTotpMessage({ text: t('settings.messages.totpNeedCode'), type: 'error' });
      return;
    }
    setEnableLoading(true);
    try {
      const data = requireResult(await enableTwoFactor({ code }));
      setTotpEnabled(true);
      setSetupData(null);
      setEnableCode('');
      setBackupCodes(data.backup_codes || []);
    } catch (err) {
      setTotpMessage({ text: (err as Error).message, type: 'error' });
    } finally {
      setEnableLoading(false);
    }
  };

  const handle2FADisable = async (e: React.FormEvent) => {
    e.preventDefault();
    setTotpMessage(null);
    if (!disableCode.trim()) {
      setTotpMessage({ text: t('settings.messages.totpNeedCode'), type: 'error' });
      return;
    }
    setDisableLoading(true);
    try {
      requireResult(await disableTwoFactor({ code: disableCode.trim() }));
      setTotpEnabled(false);
      setDisableCode('');
      setSetupData(null);
      setBackupCodes([]);
      setTotpMessage({ text: t('settings.messages.totpDisabled'), type: 'success' });
    } catch (err) {
      setTotpMessage({ text: (err as Error).message, type: 'error' });
    } finally {
      setDisableLoading(false);
    }
  };

  const handleUpdateProfile = async (e: React.FormEvent) => {
    e.preventDefault();
    setProfileMessage(null);
    setProfileLoading(true);

    try {
      const data = requireResult(await updateCurrentUserProfile({ displayName: displayName.trim() }));
      onUpdateUser({ ...user, display_name: data.display_name });
      setProfileMessage({ text: t('settings.messages.profileUpdated'), type: 'success' });
    } catch (err) {
      setProfileMessage({ text: (err as Error).message, type: 'error' });
    } finally {
      setProfileLoading(false);
    }
  };

  const handleFileChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    if (e.target.files && e.target.files.length > 0) {
      setSelectedFile(e.target.files[0]);
      setShowCropper(true);
    }
  };

  const handleCropComplete = async (croppedDataUrl: string) => {
    setShowCropper(false);
    setSelectedFile(null);
    setAvatarMessage(null);
    setAvatarLoading(true);

    const MAX_AVATAR_BYTES = 2 * 1024 * 1024;
    const commaIdx = croppedDataUrl.indexOf(',');
    const b64 = commaIdx >= 0 ? croppedDataUrl.slice(commaIdx + 1) : croppedDataUrl;
    const approxBytes = Math.ceil((b64.length * 3) / 4);
    if (approxBytes > MAX_AVATAR_BYTES) {
      setAvatarLoading(false);
      setAvatarMessage({ text: t('settings.messages.avatarTooLarge'), type: 'error' });
      return;
    }

    try {
      const data = requireResult(await uploadAvatar({ avatar: croppedDataUrl }));
      onUpdateUser({ ...user, avatar: data.avatar });
      setAvatarMessage({ text: t('settings.messages.avatarUploaded'), type: 'success' });
    } catch (err) {
      setAvatarMessage({ text: (err as Error).message, type: 'error' });
    } finally {
      setAvatarLoading(false);
    }
  };

  const handleDeleteAvatar = async () => {
    const ok = await confirm({ message: t('settings.deleteAvatarConfirm') });
    if (!ok) return;
    setAvatarMessage(null);
    setAvatarLoading(true);

    try {
      requireResult(await deleteAvatar());
      const updatedUser = { ...user };
      delete updatedUser.avatar;
      onUpdateUser(updatedUser);
      setAvatarMessage({ text: t('settings.messages.avatarDeleted'), type: 'success' });
    } catch (err) {
      setAvatarMessage({ text: (err as Error).message, type: 'error' });
    } finally {
      setAvatarLoading(false);
    }
  };

  const handleChangePassword = async (e: React.FormEvent) => {
    e.preventDefault();
    setPasswordMessage(null);

    if (newPassword !== confirmPassword) {
      setPasswordMessage({ text: t('settings.messages.passwordMismatch'), type: 'error' });
      return;
    }

    if (newPassword.length < 12) {
      setPasswordMessage({ text: t('settings.messages.passwordTooShort'), type: 'error' });
      return;
    }

    setPasswordLoading(true);
    try {
      requireResult(await changePassword({
        currentPassword,
        newPassword,
        confirmPassword,
      }));
      setPasswordMessage({ text: t('settings.messages.passwordChanged'), type: 'success' });
      setCurrentPassword('');
      setNewPassword('');
      setConfirmPassword('');
    } catch (err) {
      setPasswordMessage({ text: (err as Error).message, type: 'error' });
    } finally {
      setPasswordLoading(false);
    }
  };

  return (
    <>
      <div className="grid md:grid-cols-2 gap-6">
        {/* Left Side: Profile */}
        <div className="space-y-6">
          <div className={cardCls}>
            <div className="flex items-center gap-2 pb-3 border-b border-[var(--color-border-light)]">
              <User className="w-4 h-4 text-[var(--color-text-muted)]" aria-hidden="true" />
              <h3 className={sectionTitleCls}>{t('settings.profile')}</h3>
            </div>

            <MessageBanner message={avatarMessage} />

            <div className="flex flex-col items-center sm:flex-row gap-5 p-2 bg-[var(--color-bg-tertiary)]/50 rounded-lg border border-[var(--color-border)]/50">
              <div className="relative shrink-0">
                {userAvatar ? (
                  <img
                    src={userAvatar}
                    alt={t('settings.avatarAlt')}
                    className="w-20 h-20 shrink-0 rounded-full object-cover border border-[var(--color-border)]"
                  />
                ) : (
                  <div className="w-20 h-20 shrink-0 bg-[var(--color-bg-inverse)] text-[var(--color-text-inverse)] rounded-full flex items-center justify-center border border-[var(--color-border)]">
                    <User className="w-10 h-10" aria-hidden="true" />
                  </div>
                )}
                {avatarLoading && (
                  <div className="absolute inset-0 bg-[var(--color-bg-inverse)]/40 rounded-full flex items-center justify-center">
                    <span className="animate-spin rounded-full h-5 w-5 border-2 border-[var(--color-border)] border-t-transparent"></span>
                  </div>
                )}
              </div>

              <div className="flex-grow space-y-2.5">
                <p className="text-xs text-[var(--color-text-muted)] font-sans leading-relaxed">
                  {t('settings.avatarHint')}
                </p>
                <div className="flex flex-wrap gap-2.5">
                  <label className="ui-button-secondary flex items-center gap-1.5 px-3 py-2 text-sm font-medium cursor-pointer hover:bg-[var(--color-bg-tertiary)]">
                    <Upload className="w-3.5 h-3.5" aria-hidden="true" />
                    <span>{t('settings.selectImage')}</span>
                    <input
                      type="file"
                      accept="image/*"
                      onChange={handleFileChange}
                      className="hidden"
                    />
                  </label>

                  {user?.avatar && (
                    <button
                      onClick={handleDeleteAvatar}
                      disabled={avatarLoading}
                      className="ui-button-secondary flex items-center gap-1.5 px-3 py-2 text-sm font-medium border-[var(--color-error-border)] text-[var(--color-error-text)] cursor-pointer hover:bg-[var(--color-error-bg)] disabled:opacity-50 disabled:cursor-not-allowed"
                    >
                      <Trash2 className="w-3.5 h-3.5" aria-hidden="true" />
                      {t('settings.delete')}
                    </button>
                  )}
                </div>
              </div>
            </div>

            <div className="pt-2 border-t border-[var(--color-border-light)]">
              <h4 className={sectionTitleCls}>{t('settings.profileDetails')}</h4>
            </div>

            <MessageBanner message={profileMessage} />

            {emailChangeAvailable ? (
              <form
                onSubmit={async (e) => {
                  e.preventDefault();
                  setEmailChangeMessage(null);
                  const trimmed = newEmail.trim().toLowerCase();
                  if (!trimmed || !trimmed.includes('@') || !trimmed.includes('.')) {
                    setEmailChangeMessage({ text: t('settings.messages.emailValid'), type: 'error' });
                    return;
                  }
                  if (trimmed === (user?.email || '').toLowerCase()) {
                    setEmailChangeMessage({ text: t('settings.messages.emailSame'), type: 'error' });
                    return;
                  }
                  setEmailChangeLoading(true);
                  try {
                    const result = await requestEmailChange({ newEmail: trimmed });
                    if (result.ok === false) {
                      setEmailChangeMessage({
                        text: apiErrorMessage(result, translateApiError, t('settings.messages.emailConnectionError')),
                        type: 'error',
                      });
                    } else {
                      setNewEmail('');
                      setEmailChangeMessage({ text: t('settings.messages.emailSent'), type: 'success' });
                    }
                  } finally {
                    setEmailChangeLoading(false);
                  }
                }}
                className="space-y-4"
              >
                <div className="space-y-1.5">
                  <label className="block text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono">
                    {t('settings.currentEmail')}
                  </label>
                  <input
                    type="text"
                    disabled
                    value={user?.email || ''}
                    className="w-full px-4 py-2.5 bg-[var(--color-bg-tertiary)] border border-[var(--color-border)]/85 rounded-xl text-sm text-[var(--color-text-muted)] cursor-not-allowed font-sans font-mono"
                  />
                </div>

                <div className="space-y-1.5">
                  <label className="block text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono">
                    {t('settings.newEmail')}
                  </label>
                  <div className="relative group">
                    <span className="absolute inset-y-0 left-0 pl-3.5 flex items-center text-[var(--color-text-muted)] group-focus-within:text-[var(--color-text-primary)] transition-colors">
                      <Mail className="w-4 h-4" aria-hidden="true" />
                    </span>
                    <input
                      type="email"
                      value={newEmail}
                      onChange={(e) => setNewEmail(e.target.value)}
                      placeholder={t('settings.newEmailPlaceholder')}
                      className={`${inputCls} pl-10 pr-4`}
                    />
                  </div>
                </div>

                <MessageBanner message={emailChangeMessage} />

                <button
                  type="submit"
                  disabled={emailChangeLoading || newEmail.trim() === ''}
                  className={`w-full ${primaryBtnCls}`}
                >
                  {emailChangeLoading ? t('settings.saving') : t('settings.requestLink')}
                </button>
              </form>
            ) : (
              <div className="space-y-1.5">
                <label className="block text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono">
                  {t('settings.emailNotChangeable')}
                </label>
                <input
                  type="text"
                  disabled
                  value={user?.email || ''}
                  className="w-full px-4 py-2.5 bg-[var(--color-bg-tertiary)] border border-[var(--color-border)]/85 rounded-xl text-sm text-[var(--color-text-muted)] cursor-not-allowed font-sans"
                />
                {emailChangeAvailable === false && (
                  <p className="text-[10px] text-[var(--color-text-muted)] font-mono mt-1">
                    {t('settings.emailChangeAvailableHint')}
                  </p>
                )}
              </div>
            )}

            <div className="pt-2 border-t border-[var(--color-border-light)]">
              <h4 className={sectionTitleCls}>{t('settings.displayName')}</h4>
            </div>

            <form onSubmit={handleUpdateProfile} className="space-y-4">
              <div className="space-y-1.5">
                <label className="block text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono">
                  {t('settings.displayName')}
                </label>
                <input
                  type="text"
                  required
                  value={displayName}
                  onChange={(e) => setDisplayName(e.target.value)}
                  placeholder={t('auth.namePlaceholder')}
                  className={inputCls}
                />
              </div>

              <button
                type="submit"
                disabled={profileLoading || displayName.trim() === '' || displayName.trim() === user?.display_name}
                className={`w-full ${primaryBtnCls}`}
              >
                {profileLoading ? t('settings.saving') : t('settings.saveChanges')}
              </button>
            </form>
          </div>
        </div>

        {/* Right Side: Password & 2FA */}
        <div className="space-y-6">
          <div className={cardCls}>
            <div className="flex items-center gap-2 pb-3 border-b border-[var(--color-border-light)]">
              <Lock className="w-4 h-4 text-[var(--color-text-muted)]" aria-hidden="true" />
              <h3 className={sectionTitleCls}>{t('settings.changePassword')}</h3>
            </div>

            <MessageBanner message={passwordMessage} />

            <form onSubmit={handleChangePassword} className="space-y-4">
              <div className="space-y-1.5">
                <label className="block text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono">
                  {t('settings.currentPassword')}
                </label>
                <div className="relative group">
                  <input
                    type={showCurrentPassword ? 'text' : 'password'}
                    autoComplete="current-password"
                    name="current_password"
                    required
                    value={currentPassword}
                    onChange={(e) => setCurrentPassword(e.target.value)}
                    placeholder="••••••••"
                    className={`${inputCls} pr-10 font-mono`}
                  />
                  <button
                    type="button"
                    onClick={() => setShowCurrentPassword(!showCurrentPassword)}
                    aria-label={showCurrentPassword ? t('auth.hidePassword') : t('auth.showPassword')}
                    title={showCurrentPassword ? t('auth.hidePassword') : t('auth.showPassword')}
                    className="absolute inset-y-0 right-0 pr-3 flex items-center text-[var(--color-text-muted)] hover:text-[var(--color-text-secondary)]"
                  >
                    {showCurrentPassword ? <EyeOff className="w-4 h-4" aria-hidden="true" /> : <Eye className="w-4 h-4" aria-hidden="true" />}
                  </button>
                </div>
              </div>

              <div className="space-y-1.5">
                <label className="block text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono">
                  {t('settings.newPassword')}
                </label>
                <div className="relative group">
                  <input
                    type={showNewPassword ? 'text' : 'password'}
                    autoComplete="new-password"
                    name="new_password"
                    required
                    value={newPassword}
                    onChange={(e) => setNewPassword(e.target.value)}
                    placeholder="••••••••"
                    className={`${inputCls} pr-10 font-mono`}
                  />
                  <button
                    type="button"
                    onClick={() => setShowNewPassword(!showNewPassword)}
                    aria-label={showNewPassword ? t('auth.hidePassword') : t('auth.showPassword')}
                    title={showNewPassword ? t('auth.hidePassword') : t('auth.showPassword')}
                    className="absolute inset-y-0 right-0 pr-3 flex items-center text-[var(--color-text-muted)] hover:text-[var(--color-text-secondary)]"
                  >
                    {showNewPassword ? <EyeOff className="w-4 h-4" aria-hidden="true" /> : <Eye className="w-4 h-4" aria-hidden="true" />}
                  </button>
                </div>
              </div>

              <div className="space-y-1.5">
                <label className="block text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono">
                  {t('settings.confirmPassword')}
                </label>
                <div className="relative group">
                  <input
                    type={showConfirmPassword ? 'text' : 'password'}
                    autoComplete="new-password"
                    name="confirm_password"
                    required
                    value={confirmPassword}
                    onChange={(e) => setConfirmPassword(e.target.value)}
                    placeholder="••••••••"
                    className={`${inputCls} pr-10 font-mono`}
                  />
                  <button
                    type="button"
                    onClick={() => setShowConfirmPassword(!showConfirmPassword)}
                    aria-label={showConfirmPassword ? t('auth.hidePassword') : t('auth.showPassword')}
                    title={showConfirmPassword ? t('auth.hidePassword') : t('auth.showPassword')}
                    className="absolute inset-y-0 right-0 pr-3 flex items-center text-[var(--color-text-muted)] hover:text-[var(--color-text-secondary)]"
                  >
                    {showConfirmPassword ? <EyeOff className="w-4 h-4" aria-hidden="true" /> : <Eye className="w-4 h-4" aria-hidden="true" />}
                  </button>
                </div>
              </div>

              <button
                type="submit"
                disabled={passwordLoading || !currentPassword || !newPassword || !confirmPassword}
                className={`w-full ${primaryBtnCls}`}
              >
                {passwordLoading ? t('settings.changing') : t('settings.changePassword')}
              </button>
            </form>
          </div>

          {/* 2FA Section */}
          <div className={cardCls}>
            <div className="flex items-center justify-between gap-2 pb-3 border-b border-[var(--color-border-light)]">
              <div className="flex items-center gap-2">
                <ShieldCheck className="w-4 h-4 text-[var(--color-text-muted)]" aria-hidden="true" />
                <h3 className={sectionTitleCls}>{t('settings.twoFactor')}</h3>
              </div>
              {totpStatusLoading ? (
                <span className="text-[10px] font-mono text-[var(--color-text-muted)]">…</span>
              ) : totpEnabled ? (
                <span className="ui-badge ui-badge-success">{t('settings.active')}</span>
              ) : (
                <span className="text-[10px] font-mono font-bold text-[var(--color-text-muted)] bg-[var(--color-bg-secondary)] border border-[var(--color-border)] px-2 py-0.5 rounded-full">{t('settings.inactive')}</span>
              )}
            </div>

            <MessageBanner message={totpMessage} />

            {backupCodes.length > 0 ? (
              <div className="space-y-3">
                <p className="text-[11px] text-[var(--color-text-secondary)] font-sans leading-relaxed">
                  {t('settings.backupCodesHint')}
                </p>
                <div className="grid grid-cols-2 gap-2">
                  {backupCodes.map((code) => (
                    <div key={code} className="px-3 py-2 bg-[var(--color-bg-secondary)]/55 border border-[var(--color-border)] rounded-lg text-center font-mono text-sm tracking-widest text-[var(--color-text-primary)]">
                      {code}
                    </div>
                  ))}
                </div>
                <button
                  type="button"
                  onClick={() => {
                    void (async () => {
                      try {
                        if (!navigator.clipboard) throw new Error('Clipboard unavailable');
                        await navigator.clipboard.writeText(backupCodes.join('\n'));
                        setTotpMessage({ text: t('settings.copied'), type: 'success' });
                      } catch {
                        setTotpMessage({ text: t('settings.copyFailed'), type: 'error' });
                      }
                    })();
                  }}
                  className={`w-full ${primaryBtnCls}`}
                >
                  {t('settings.copyCodes')}
                </button>
              </div>
            ) : setupData ? (
              <form onSubmit={handle2FAEnable} className="space-y-4">
                <div className="flex flex-col items-center gap-3">
                  {setupData.qr_png.startsWith('data:image/') ? (
                    <img src={setupData.qr_png} alt={t('settings.qrCodeAlt')} className="w-44 h-44 border border-[var(--color-border)] bg-[var(--color-bg-secondary)] p-2 [image-rendering:pixelated]" />
                  ) : (
                    <div className="w-44 h-44 border border-[var(--color-border)] bg-[var(--color-bg-secondary)] p-2 flex items-center justify-center text-[10px] text-[var(--color-text-muted)] text-center font-mono">
                      {t('settings.messages.qrInvalid')}
                    </div>
                  )}
                  <p className="text-[10px] font-mono text-[var(--color-text-muted)] break-all text-center px-2">
                    {setupData.secret}
                  </p>
                </div>
                <div className="space-y-1.5">
                  <label className="block text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono">
                    {t('settings.confirmCode')}
                  </label>
                  <input
                    type="text"
                    inputMode="numeric"
                    required
                    value={enableCode}
                    onChange={(e) => setEnableCode(e.target.value)}
                    placeholder="123456"
                    className={`${inputCls} tracking-[0.4em] text-center font-mono`}
                  />
                </div>
                <div className="flex gap-2">
                  <button
                    type="submit"
                    disabled={enableLoading || !enableCode}
                    className={`flex-1 ${primaryBtnCls}`}
                  >
                    {enableLoading ? t('settings.activating') : t('settings.activate')}
                  </button>
                  <button
                    type="button"
                    onClick={() => { setSetupData(null); setEnableCode(''); }}
                    className="px-4 py-2.5 rounded-xl text-xs font-mono border border-[var(--color-border)] text-[var(--color-text-secondary)] hover:bg-[var(--color-bg-tertiary)] transition-all cursor-pointer"
                  >
                    {t('common.cancel')}
                  </button>
                </div>
              </form>
            ) : totpEnabled ? (
              <form onSubmit={handle2FADisable} className="space-y-4">
                <p className="text-[11px] text-[var(--color-text-secondary)] font-sans leading-relaxed">
                  {t('settings.disableHint')}
                </p>
                <div className="space-y-1.5">
                  <label className="block text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono">
                    {t('settings.confirmCode')}
                  </label>
                  <input
                    type="text"
                    inputMode="numeric"
                    autoComplete="one-time-code"
                    name="disable_code"
                    required
                    value={disableCode}
                    onChange={(e) => setDisableCode(e.target.value)}
                    placeholder="123456"
                    className={`${inputCls} font-mono`}
                  />
                </div>
                <button
                  type="submit"
                  disabled={disableLoading || !disableCode.trim()}
                  className="w-full bg-[var(--color-error-bg)] text-[var(--color-error-text)] border border-[var(--color-error-border)] py-2.5 rounded-xl text-xs font-bold font-mono transition-all disabled:opacity-50 disabled:cursor-not-allowed uppercase tracking-wider cursor-pointer"
                >
                  {disableLoading ? t('settings.deactivating') : t('settings.deactivate')}
                </button>
              </form>
            ) : (
              <div className="space-y-4">
                <p className="text-[11px] text-[var(--color-text-secondary)] font-sans leading-relaxed">
                  {t('settings.setupHint')}
                </p>
                <button
                  type="button"
                  onClick={handle2FASetup}
                  disabled={setupLoading}
                  className={`w-full ${primaryBtnCls}`}
                >
                  {setupLoading ? t('settings.preparing') : t('settings.setup')}
                </button>
              </div>
            )}
          </div>
        </div>
      </div>

      {showCropper && selectedFile && (
        <AvatarCropper
          file={selectedFile}
          onCrop={handleCropComplete}
          onCancel={() => {
            setShowCropper(false);
            setSelectedFile(null);
          }}
        />
      )}
    </>
  );
}
