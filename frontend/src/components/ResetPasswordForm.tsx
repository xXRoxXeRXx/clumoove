import { useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';
import { Card } from '@astryxdesign/core/Card';
import { useApiError } from '../utils/apiError';
import { apiErrorMessage } from '../utils/apiClient';
import { resetPassword } from '../api/auth';
import { Button } from './Button';
import { ProgressBar } from './ProgressBar';

interface ResetPasswordFormProps {
  token: string;
  onSuccess: () => void;
}

type PasswordStrengthLabel = 'weak' | 'medium' | 'strong' | '';

function getPasswordStrength(password: string): { score: number; label: PasswordStrengthLabel; color: string } {
  if (password.length === 0) return { score: 0, label: '', color: '' };
  let score = 0;
  if (password.length >= 12) score++;
  if (password.length >= 16) score++;
  if (/[A-Z]/.test(password) && /[a-z]/.test(password)) score++;
  if (/\d/.test(password)) score++;
  if (/[^A-Za-z0-9]/.test(password)) score++;

  if (score <= 1) return { score, label: 'weak', color: 'ui-progress-error' };
  if (score <= 3) return { score, label: 'medium', color: 'ui-progress-warning' };
  return { score, label: 'strong', color: 'ui-progress-success' };
}

export function ResetPasswordForm({ token, onSuccess }: ResetPasswordFormProps) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const [password, setPassword] = useState<string>('');
  const [confirmPassword, setConfirmPassword] = useState<string>('');
  const [showPassword, setShowPassword] = useState<boolean>(false);
  const [showConfirmPassword, setShowConfirmPassword] = useState<boolean>(false);
  const [error, setError] = useState<string>('');
  const [loading, setLoading] = useState<boolean>(false);
  const [success, setSuccess] = useState<boolean>(false);
  const redirectTimerRef = useRef<number | null>(null);

  const strength = getPasswordStrength(password);

  useEffect(() => {
    return () => {
      if (redirectTimerRef.current !== null) window.clearTimeout(redirectTimerRef.current);
    };
  }, []);

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');

    if (password.length < 12) {
      setError(t('reset.tooShort'));
      return;
    }

    if (password !== confirmPassword) {
      setError(t('reset.mismatch'));
      return;
    }

    setLoading(true);

    try {
      const result = await resetPassword({ token, newPassword: password });
      if (result.ok === false) throw new Error(apiErrorMessage(result, translateApiError, t('reset.networkError')));

      setSuccess(true);
      redirectTimerRef.current = window.setTimeout(onSuccess, 1500);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : t('reset.networkError'));
    } finally {
      setLoading(false);
    }
  };

  if (success) {
    return (
      <div className="max-w-md w-full mx-auto my-8 px-4">
        <Card padding={6} elevation="low">
          <div className="flex flex-col items-center gap-3 py-4 text-center">
            <h1 className="font-display font-semibold text-xl text-[var(--color-text-primary)] tracking-tight">
              {t('reset.changed')}
            </h1>
            <p className="text-sm text-[var(--color-text-secondary)] leading-relaxed">
              {t('reset.redirecting')}
            </p>
          </div>
        </Card>
      </div>
    );
  }

  return (
    <div className="max-w-md w-full mx-auto my-8 px-4">
      <Card padding={6} elevation="low">
        <div className="flex flex-col items-center mb-6">
          <h1 className="font-display font-semibold text-2xl text-[var(--color-text-primary)] tracking-tight">
            {t('reset.title')}
          </h1>
          <p className="text-xs text-[var(--color-text-secondary)] mt-1">
            {t('reset.portal')}
          </p>
        </div>

        {error && (
          <div role="alert" className="mb-5">
            <Banner status="error" title={error} />
          </div>
        )}

        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="space-y-1.5">
            <label htmlFor="reset-password" className="ui-field-label">
              {t('auth.newPassword')}
            </label>
            <div className="relative">
              <input
                id="reset-password"
                type={showPassword ? 'text' : 'password'}
                required
                autoComplete="new-password"
                placeholder="••••••••"
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                className="ui-input w-full px-3.5 py-2.5 text-sm"
              />
              <button
                type="button"
                onClick={() => setShowPassword(!showPassword)}
                className="absolute inset-y-0 right-0 pr-3.5 flex items-center text-[var(--color-text-secondary)] hover:text-[var(--color-text-primary)] transition-colors"
                aria-label={showPassword ? t('auth.hidePassword') : t('auth.showPassword')}
              >
                <span className="text-xs">{showPassword ? t('auth.hidePassword') : t('auth.showPassword')}</span>
              </button>
            </div>

            {password.length > 0 && (
              <div className="flex items-center gap-2 mt-2">
                <ProgressBar label={t('reset.passwordStrength')} value={(strength.score / 5) * 100} className="flex-1" indicatorClassName={strength.color} />
                <span className="text-xs text-[var(--color-text-secondary)]">{t(`reset.strength.${strength.label}`)}</span>
              </div>
            )}
          </div>

          <div className="space-y-1.5">
            <label htmlFor="reset-confirm-password" className="ui-field-label">
              {t('settings.confirmPassword')}
            </label>
            <div className="relative">
              <input
                id="reset-confirm-password"
                type={showConfirmPassword ? 'text' : 'password'}
                required
                autoComplete="new-password"
                placeholder="••••••••"
                value={confirmPassword}
                onChange={(e) => setConfirmPassword(e.target.value)}
                className="ui-input w-full px-3.5 py-2.5 text-sm"
              />
              <button
                type="button"
                onClick={() => setShowConfirmPassword(!showConfirmPassword)}
                className="absolute inset-y-0 right-0 pr-3.5 flex items-center text-[var(--color-text-secondary)] hover:text-[var(--color-text-primary)] transition-colors"
                aria-label={showConfirmPassword ? t('auth.hidePassword') : t('auth.showPassword')}
              >
                <span className="text-xs">{showConfirmPassword ? t('auth.hidePassword') : t('auth.showPassword')}</span>
              </button>
            </div>
          </div>

          <Button
            type="submit"
            variant="primary"
            loading={loading}
            disabled={password.length < 12 || password !== confirmPassword}
            className="mt-2 w-full"
          >
            {loading ? t('common.processing') : t('reset.submit')}
          </Button>
        </form>
      </Card>
    </div>
  );
}
