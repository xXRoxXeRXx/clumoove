import { useState, useEffect } from 'react';
import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';
import { Card } from '@astryxdesign/core/Card';
import { EyeIcon as Eye, EyeSlashIcon as EyeOff } from './icons';
import { Button } from './Button';
import type { User as UserType } from '../types';
import { useApiError } from '../utils/apiError';
import { apiErrorMessage } from '../utils/apiClient';
import { authenticate, changePasswordWithSession, getAuthSettings, getPasswordResetAvailability, requestPasswordReset, setupAdmin, submitTotp } from '../api/auth';
import { logger } from '../utils/logger';

interface AuthFormProps {
  onAuthSuccess: (token: string, user: UserType) => void;
}

const authInputClass = 'ui-input w-full px-3.5 py-2.5 text-sm transition-colors';
const authLinkClass = 'ui-link hover:underline cursor-pointer';

export function AuthForm({ onAuthSuccess }: AuthFormProps) {
	const { t, i18n } = useTranslation();
	const language = i18n.language?.startsWith('de') ? 'de' : 'en';
  const translateApiError = useApiError();
  const [isLogin, setIsLogin] = useState<boolean>(true);
  const [email, setEmail] = useState<string>('');
  const [password, setPassword] = useState<string>('');
  const [displayName, setDisplayName] = useState<string>('');
  const [showPassword, setShowPassword] = useState<boolean>(false);
  const [error, setError] = useState<string>('');
  const [successMessage, setSuccessMessage] = useState<string>('');
  const [loading, setLoading] = useState<boolean>(false);
  const [registrationsEnabled, setRegistrationsEnabled] = useState<boolean>(false);
  const [passwordResetAvailable, setPasswordResetAvailable] = useState<boolean>(false);
  const [forgotMode, setForgotMode] = useState<boolean>(false);
  const [resetEmailSent, setResetEmailSent] = useState<boolean>(false);
  const [totpSession, setTotpSession] = useState<string>('');
  const [otpCode, setOtpCode] = useState<string>('');
  const [otpError, setOtpError] = useState<string>('');
  // The server can no longer check authenticator codes, only backup codes.
  const [backupCodeOnly, setBackupCodeOnly] = useState<boolean>(false);
  const [lockSeconds, setLockSeconds] = useState<number>(0);

  const [mustChangeSession, setMustChangeSession] = useState<string>('');
  const [newPassword, setNewPassword] = useState<string>('');
  const [confirmNewPassword, setConfirmNewPassword] = useState<string>('');
  const [mustChangeError, setMustChangeError] = useState<string>('');
  const [needsSetup, setNeedsSetup] = useState<boolean>(false);
  const isLocked = lockSeconds > 0;

  useEffect(() => {
    let cancelled = false;
    void getAuthSettings()
      .then((result) => {
        if (cancelled) return;
        if (result.ok === false) {
          logger.error('Failed to fetch settings', result);
          return;
        }
        if (result.data) {
          setRegistrationsEnabled(String(result.data.registrations_enabled) === 'true');
          if (result.data.needs_setup === true) {
            setNeedsSetup(true);
          }
        }
      });
    return () => { cancelled = true; };
  }, []);

  useEffect(() => {
    let cancelled = false;
    void getPasswordResetAvailability()
      .then((result) => {
        if (cancelled) return;
        if (result.ok === false) {
          logger.error('Failed to fetch password reset availability', result);
          return;
        }
        if (result.data?.available === true) {
          setPasswordResetAvailable(true);
        }
      });
    return () => { cancelled = true; };
  }, []);

  useEffect(() => {
    if (!isLocked) return;
    const timer = setInterval(() => {
      setLockSeconds((s) => (s > 0 ? s - 1 : 0));
    }, 1000);
    return () => clearInterval(timer);
  }, [isLocked]);

  const handleForgotPassword = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setLoading(true);

    const trimmedEmail = email.trim();
    if (!trimmedEmail) {
      setError(t('auth.enterEmail'));
      setLoading(false);
      return;
    }

    try {
      const result = await requestPasswordReset({ email: trimmedEmail });

      if (result.ok === false) {
        throw new Error(apiErrorMessage(result, translateApiError, t('reset.networkError')));
      }

      setResetEmailSent(true);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : t('reset.networkError'));
    } finally {
      setLoading(false);
    }
  };

  const handleOTPSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setOtpError('');
    setLoading(true);

    const code = otpCode.trim();
    if (!code) {
      setOtpError(t('errors.TOTP_CODE_REQUIRED'));
      setLoading(false);
      return;
    }

    try {
      const result = await submitTotp({ tempSession: totpSession, code });

      if (result.ok === false) {
        if (result.status === 429) {
          const retryAfter = Number(result.retryAfter || '900');
          setLockSeconds(retryAfter);
          setOtpError(t('auth.totpLocked'));
          return;
        }
        if (result.errorCode === 'TOTP_SECRET_UNREADABLE') {
          setBackupCodeOnly(true);
          setOtpCode('');
        }
        throw new Error(apiErrorMessage(result, translateApiError, t('reset.networkError')));
      }

      const data = result.data;
      if (data.must_change_password && data.temp_session) {
        setMustChangeSession(data.temp_session);
        setTotpSession('');
        setNewPassword('');
        setConfirmNewPassword('');
        setMustChangeError('');
        setOtpError('');
        return;
      }
      if (!data.access_token || !data.user) {
        throw new Error(translateApiError('UNKNOWN'));
      }
      onAuthSuccess(data.access_token, data.user);
    } catch (err: unknown) {
      setOtpError(err instanceof Error ? err.message : t('reset.networkError'));
    } finally {
      setLoading(false);
    }
  };

  const handleMustChangeSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setMustChangeError('');
    setLoading(true);
    if (newPassword.length < 12) {
      setMustChangeError(t('reset.tooShort'));
      setLoading(false);
      return;
    }
    if (newPassword !== confirmNewPassword) {
      setMustChangeError(t('reset.mismatch'));
      setLoading(false);
      return;
    }
    try {
      const result = await changePasswordWithSession({ session: mustChangeSession, newPassword, confirmPassword: confirmNewPassword });
      if (result.ok === false) {
        throw new Error(apiErrorMessage(result, translateApiError, t('reset.networkError')));
      }
      const data = result.data;
      if (data.totp_required && data.temp_session) {
        setMustChangeSession('');
        setTotpSession(data.temp_session);
        setOtpCode('');
        setOtpError('');
        return;
      }
      if (!data.access_token || !data.user) {
        throw new Error(translateApiError('UNKNOWN'));
      }
      onAuthSuccess(data.access_token, data.user);
    } catch (err: unknown) {
      setMustChangeError(err instanceof Error ? err.message : t('reset.networkError'));
    } finally {
      setLoading(false);
    }
  };

  if (mustChangeSession) {
    return (
      <div className="max-w-md w-full mx-auto my-8 px-4 relative">
        <Card padding={6} elevation="low">
          <div className="flex flex-col items-center mb-6">
            <div className="mb-3 text-sm font-semibold text-[var(--color-text-secondary)]">
              <span className="text-sm font-semibold" aria-hidden="true">Clumoove</span>
            </div>
            <h1 className="font-display font-semibold text-2xl text-[var(--color-text-primary)] tracking-tight">
              {t('auth.mustChangePassword')}
            </h1>
            <p className="text-xs text-[var(--color-text-secondary)] mt-1">
              {t('auth.setNewPassword')}
            </p>
          </div>

          {mustChangeError && (
            <div role="alert" className="mb-5">
              <Banner status="error" title={mustChangeError} />
            </div>
          )}

          <form onSubmit={handleMustChangeSubmit} className="space-y-4">
            <div className="space-y-1.5">
              <label htmlFor="must-change-new-password" className="ui-field-label">
                {t('auth.newPassword')}
              </label>
              <input
                id="must-change-new-password"
                type="password"
                autoComplete="new-password"
                name="new_password"
                autoFocus
                required
                value={newPassword}
                onChange={(e) => setNewPassword(e.target.value)}
                className={authInputClass}
              />
            </div>
            <div className="space-y-1.5">
              <label htmlFor="must-change-confirm-password" className="ui-field-label">
                {t('auth.confirmPassword')}
              </label>
              <input
                id="must-change-confirm-password"
                type="password"
                autoComplete="new-password"
                name="confirm_password"
                required
                value={confirmNewPassword}
                onChange={(e) => setConfirmNewPassword(e.target.value)}
                className={authInputClass}
              />
            </div>

            <Button type="submit" variant="primary" loading={loading} className="w-full mt-2">
              {loading ? t('common.processing') : t('auth.changePassword')}
            </Button>
          </form>
        </Card>
      </div>
    );
  }

  if (totpSession) {
    return (
      <div className="max-w-md w-full mx-auto my-8 px-4 relative">
        <Card padding={6} elevation="low">
          <div className="flex flex-col items-center mb-6">
            <div className="mb-3 text-sm font-semibold text-[var(--color-text-secondary)]">
              <span className="text-sm font-semibold" aria-hidden="true">Clumoove</span>
            </div>
            <h1 className="font-display font-semibold text-2xl text-[var(--color-text-primary)] tracking-tight">
              {t('auth.totpTitle')}
            </h1>
            <p className="text-xs text-[var(--color-text-secondary)] mt-1">
              {t('auth.totpEnterCode')}
            </p>
          </div>

          {otpError && (
            <div role="alert" className="mb-5">
              <Banner status="error" title={otpError} />
            </div>
          )}

          <form onSubmit={handleOTPSubmit} className="space-y-4">
            <div className="space-y-1.5">
              <label htmlFor="totp-code" className="ui-field-label">
                {backupCodeOnly ? t('auth.backupCode') : t('auth.authenticatorCode')}
              </label>
              <input
                id="totp-code"
                type="text"
                inputMode={backupCodeOnly ? 'text' : 'numeric'}
                autoCapitalize="characters"
                autoComplete={backupCodeOnly ? 'off' : 'one-time-code'}
                autoFocus
                required
                placeholder={backupCodeOnly ? undefined : '123456'}
                value={otpCode}
                onChange={(e) => setOtpCode(e.target.value)}
                className={`${authInputClass} tracking-[0.5em] text-center`}
              />
            </div>

            {lockSeconds > 0 && (
              <p className="text-center text-xs text-[var(--color-text-error)]">
                {t('auth.lockedRetry', { time: `${Math.floor(lockSeconds / 60)}:${(lockSeconds % 60).toString().padStart(2, '0')}` })}
              </p>
            )}

            <Button type="submit" variant="primary" loading={loading} disabled={lockSeconds > 0} className="w-full mt-2">
              {loading ? t('common.processing') : t('auth.verify')}
            </Button>
          </form>

          <div className="mt-6 text-center text-xs text-[var(--color-text-secondary)] border-t border-[var(--color-border)] pt-5">
            <button
              type="button"
              onClick={() => {
                setTotpSession('');
                setOtpCode('');
                setOtpError('');
                setBackupCodeOnly(false);
                setLockSeconds(0);
              }}
              className={authLinkClass}
            >
              {t('common.cancel')}
            </button>
          </div>
        </Card>
      </div>
    );
  }

  if (forgotMode) {
    return (
      <div className="max-w-md w-full mx-auto my-8 px-4 relative">
        <Card padding={6} elevation="low">
          <div className="flex flex-col items-center mb-6">
            <div className="mb-3 text-sm font-semibold text-[var(--color-text-secondary)]">
              <span className="text-sm font-semibold" aria-hidden="true">Clumoove</span>
            </div>
            <h1 className="font-display font-semibold text-2xl text-[var(--color-text-primary)] tracking-tight">
              {t('auth.forgotTitle')}
            </h1>
            <p className="text-xs text-[var(--color-text-secondary)] mt-1">
              {t('auth.portalLogin')}
            </p>
          </div>

          {!resetEmailSent ? (
            <>
              {error && (
                <div role="alert" className="mb-5">
                  <Banner status="error" title={error} />
                </div>
              )}

              <form onSubmit={handleForgotPassword} className="space-y-4">
                <div className="space-y-1.5">
                  <label htmlFor="forgot-email" className="ui-field-label">
                    {t('auth.email')}
                  </label>
                  <input
                    id="forgot-email"
                    type="email"
                    required
                    autoComplete="email"
                    placeholder={t('auth.emailPlaceholder')}
                    value={email}
                    onChange={(e) => setEmail(e.target.value)}
                    className={authInputClass}
                  />
                </div>

                <Button type="submit" variant="primary" loading={loading} className="w-full mt-2">
                  {loading ? t('common.processing') : t('auth.sendLink')}
                </Button>
              </form>
            </>
          ) : (
            <div className="mb-5">
              <Banner status="success" title={t('auth.forgotSent')} />
            </div>
          )}

          <div className="mt-6 text-center text-xs text-[var(--color-text-secondary)] border-t border-[var(--color-border)] pt-5">
            <button
              type="button"
              onClick={() => {
                setForgotMode(false);
                setResetEmailSent(false);
                setError('');
              }}
              className={authLinkClass}
            >
              {t('auth.backToLogin')}
            </button>
          </div>
        </Card>
      </div>
    );
  }

  const handleSetupAdminSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setSuccessMessage('');
    setLoading(true);

    const trimmedEmail = email.trim();
    const trimmedName = displayName.trim();

    if (!trimmedEmail || !password || !trimmedName) {
      setError(t('auth.fillAllFields'));
      setLoading(false);
      return;
    }

    if (password.length < 12) {
      setError(translateApiError('PASSWORD_TOO_SHORT'));
      setLoading(false);
      return;
    }

    try {
      const result = await setupAdmin({ email: trimmedEmail, password, displayName: trimmedName, language });

      if (result.ok === false) {
        throw new Error(apiErrorMessage(result, translateApiError, t('reset.networkError')));
      }

      const data = result.data;
      if (!data.access_token || !data.user) {
        throw new Error(translateApiError('UNKNOWN'));
      }
      onAuthSuccess(data.access_token, data.user);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : t('reset.networkError'));
    } finally {
      setLoading(false);
    }
  };

  if (needsSetup) {
    return (
      <div className="max-w-md w-full mx-auto my-8 px-4 relative">
        <Card padding={6} elevation="low">
          <div className="flex flex-col items-center mb-6">
            <div className="mb-3 text-sm font-semibold text-[var(--color-text-secondary)]">
              <span className="text-sm font-semibold" aria-hidden="true">Clumoove</span>
            </div>
            <h1 className="font-display font-semibold text-2xl text-[var(--color-text-primary)] tracking-tight text-center">
              {t('auth.setupAdminTitle')}
            </h1>
            <p className="text-xs text-[var(--color-text-secondary)] text-center mt-2 leading-relaxed">
              {t('auth.setupAdminSubtitle')}
            </p>
          </div>

          {error && (
            <div role="alert" className="mb-5">
              <Banner status="error" title={error} />
            </div>
          )}

          <form onSubmit={handleSetupAdminSubmit} className="space-y-4">
            <div className="space-y-1.5">
              <label htmlFor="setup-name" className="ui-field-label">
                {t('auth.name')}
              </label>
              <input
                id="setup-name"
                type="text"
                required
                placeholder={t('auth.namePlaceholder')}
                value={displayName}
                onChange={(e) => setDisplayName(e.target.value)}
                className={authInputClass}
              />
            </div>

            <div className="space-y-1.5">
              <label htmlFor="setup-email" className="ui-field-label">
                {t('auth.email')}
              </label>
              <input
                id="setup-email"
                type="email"
                required
                autoComplete="email"
                placeholder={t('auth.emailPlaceholder')}
                value={email}
                onChange={(e) => setEmail(e.target.value)}
                className={authInputClass}
              />
            </div>

            <div className="space-y-1.5">
              <label htmlFor="setup-password" className="ui-field-label">
                {t('auth.password')}
              </label>
              <div className="relative">
                <input
                  id="setup-password"
                  type={showPassword ? 'text' : 'password'}
                  required
                  placeholder={t('auth.passwordPlaceholder')}
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                  className={`${authInputClass} pr-10`}
                />
                <button
                  type="button"
                  onClick={() => setShowPassword(!showPassword)}
                  className="absolute inset-y-0 right-0 pr-3 flex items-center text-[var(--color-text-secondary)] hover:text-[var(--color-text-primary)] transition-colors"
                  aria-label={showPassword ? t('auth.hidePassword') : t('auth.showPassword')}
                  title={showPassword ? t('auth.hidePassword') : t('auth.showPassword')}
                >
                  {showPassword ? <EyeOff className="w-4 h-4" /> : <Eye className="w-4 h-4" />}
                </button>
              </div>
            </div>

            <Button type="submit" variant="primary" loading={loading} className="w-full mt-4">
              {loading ? `${t('auth.createAdminAccount')}...` : t('auth.createAdminAccount')}
            </Button>
          </form>
        </Card>
      </div>
    );
  }

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setSuccessMessage('');
    setLoading(true);

    const trimmedEmail = email.trim();
    if (!trimmedEmail || !password || (!isLogin && !displayName.trim())) {
      setError(t('auth.fillAllFields'));
      setLoading(false);
      return;
    }

    const payload = isLogin
      ? { email: trimmedEmail, password }
		: { email: trimmedEmail, password, display_name: displayName.trim(), language };

    try {
      const result = await authenticate({ mode: isLogin ? 'login' : 'register', payload });

      if (result.ok === false) {
        throw new Error(apiErrorMessage(result, translateApiError, t('reset.networkError')));
      }

      if (isLogin) {
        const data = result.data;
        if (data.must_change_password && data.temp_session) {
          setMustChangeSession(data.temp_session);
          setNewPassword('');
          setConfirmNewPassword('');
          setMustChangeError('');
          setError('');
        } else if (data.totp_required && data.temp_session) {
          setTotpSession(data.temp_session);
          setOtpCode('');
          setOtpError('');
          setError('');
        } else if (data.access_token && data.user) {
          onAuthSuccess(data.access_token, data.user);
        } else {
          throw new Error(translateApiError('UNKNOWN'));
        }
      } else {
        // Registration success: switch to login and show success message
        setIsLogin(true);
        setPassword('');
        setSuccessMessage(t('auth.registrationSuccess'));
      }
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : t('reset.networkError'));
      setSuccessMessage('');
    } finally {
      setLoading(false);
    }
  };

  return (
    <div className="max-w-md w-full mx-auto my-8 px-4 relative">
      <Card padding={6} elevation="low">
        <div className="flex flex-col items-center mb-6">
          <div className="mb-3 text-sm font-semibold text-[var(--color-text-secondary)]">
            <span className="text-sm font-semibold" aria-hidden="true">Clumoove</span>
          </div>
          <h1 className="font-display font-semibold text-2xl text-[var(--color-text-primary)] tracking-tight">
            {isLogin ? t('auth.welcomeBack') : t('auth.createAccount')}
          </h1>
          <p className="text-xs text-[var(--color-text-secondary)] mt-1">
            {isLogin ? t('auth.portalLogin') : t('auth.portalRegister')}
          </p>
        </div>

        {error && (
          <div role="alert" className="mb-5">
            <Banner status="error" title={error} />
          </div>
        )}

        {successMessage && (
          <div className="mb-5">
            <Banner status="success" title={successMessage} />
          </div>
        )}

        <form onSubmit={handleSubmit} className="space-y-4">
          {!isLogin && (
            <div className="space-y-1.5">
              <label htmlFor="auth-name" className="ui-field-label">
                {t('auth.name')}
              </label>
              <input
                id="auth-name"
                type="text"
                required
                placeholder={t('auth.namePlaceholder')}
                value={displayName}
                onChange={(e) => setDisplayName(e.target.value)}
                className={authInputClass}
              />
            </div>
          )}

          <div className="space-y-1.5">
            <label htmlFor="auth-email" className="ui-field-label">
              {t('auth.email')}
            </label>
            <input
              id="auth-email"
              type="email"
              required
              autoComplete="email"
              placeholder={t('auth.emailPlaceholder')}
              value={email}
              onChange={(e) => setEmail(e.target.value)}
              className={authInputClass}
            />
          </div>

          <div className="space-y-1.5">
            <label htmlFor="auth-password" className="ui-field-label">
              {t('auth.password')}
            </label>
            <div className="relative">
              <input
                id="auth-password"
                type={showPassword ? 'text' : 'password'}
                required
                autoComplete={isLogin ? 'current-password' : 'new-password'}
                placeholder={t('auth.passwordPlaceholder')}
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                className={`${authInputClass} pr-10`}
              />
              <button
                type="button"
                onClick={() => setShowPassword(!showPassword)}
                aria-label={showPassword ? t('auth.hidePassword') : t('auth.showPassword')}
                title={showPassword ? t('auth.hidePassword') : t('auth.showPassword')}
                className="absolute inset-y-0 right-0 pr-3 flex items-center text-[var(--color-text-secondary)] hover:text-[var(--color-text-primary)] transition-colors"
              >
                {showPassword ? <EyeOff className="w-4 h-4" /> : <Eye className="w-4 h-4" />}
              </button>
            </div>
          </div>

          {isLogin && passwordResetAvailable && (
            <div className="mt-2 text-center">
              <button
                type="button"
                onClick={() => {
                  setForgotMode(true);
                  setError('');
                }}
                className="ui-link text-xs underline-offset-2 hover:underline"
              >
                {t('auth.forgotPassword')}
              </button>
            </div>
          )}

          <Button type="submit" variant="primary" loading={loading} className="w-full mt-2">
            {loading ? t('common.processing') : isLogin ? t('auth.login') : t('auth.register')}
          </Button>
        </form>

        <div className="mt-6 text-center text-xs text-[var(--color-text-secondary)] border-t border-[var(--color-border)] pt-5">
          {isLogin ? (
            registrationsEnabled ? (
              <p>
                {t('auth.noAccount')}{' '}
                <button
                  type="button"
                  onClick={() => {
                    setIsLogin(false);
                    setError('');
                  }}
                  className={authLinkClass}
                >
                  {t('auth.register')}
                </button>
              </p>
            ) : (
              <p className="text-[var(--color-text-secondary)]">
                {t('auth.registrationsDisabled')}
              </p>
            )
          ) : (
            <p>
              {t('auth.hasAccount')}{' '}
              <button
                type="button"
                onClick={() => {
                  setIsLogin(true);
                  setError('');
                }}
                className={authLinkClass}
              >
                {t('auth.login')}
              </button>
            </p>
          )}
        </div>
      </Card>
    </div>
  );
}
