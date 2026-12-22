import { useState, useEffect, useRef } from 'react';
import { useTranslation } from 'react-i18next';
import { Card } from '@astryxdesign/core/Card';
import { LoadingIndicator } from './LoadingIndicator';
import { useApiError } from '../utils/apiError';
import { confirmEmailChange } from '../api/auth';
interface ConfirmEmailChangeFormProps {
  token: string;
  onSuccess: () => void;
}

export function ConfirmEmailChangeForm({ token, onSuccess }: ConfirmEmailChangeFormProps) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const [errorCode, setErrorCode] = useState<string>('');
  const [loading, setLoading] = useState<boolean>(true);
  const [success, setSuccess] = useState<boolean>(false);
  const onSuccessRef = useRef(onSuccess);

  useEffect(() => {
    onSuccessRef.current = onSuccess;
  }, [onSuccess]);

  useEffect(() => {
    let cancelled = false;
    let redirectTimer: number | undefined;

    const confirm = async () => {
      setLoading(true);
      setErrorCode('');
      try {
        const result = await confirmEmailChange({ token });

        if (result.ok === false) {
          if (!cancelled) setErrorCode(result.networkError ? 'NETWORK' : (result.errorCode || 'UNKNOWN'));
          return;
        }

        if (!cancelled) {
          setSuccess(true);
          redirectTimer = window.setTimeout(() => onSuccessRef.current(), 1800);
        }
      } finally {
        if (!cancelled) setLoading(false);
      }
    };

    void confirm();
    return () => {
      cancelled = true;
      if (redirectTimer !== undefined) window.clearTimeout(redirectTimer);
    };
  }, [token]);

  if (loading) {
    return (
      <div className="max-w-md w-full mx-auto my-8 px-4">
        <Card padding={6} elevation="low">
          <div className="flex flex-col items-center gap-4 py-4 text-center">
            <LoadingIndicator label={t('confirmEmail.pleaseWait')} />
            <h1 className="font-display font-semibold text-xl text-[var(--color-text-primary)] tracking-tight">
              {t('confirmEmail.changing')}
            </h1>
            <p className="text-sm text-[var(--color-text-secondary)] leading-relaxed">
              {t('confirmEmail.pleaseWait')}
            </p>
          </div>
        </Card>
      </div>
    );
  }

  if (success) {
    return (
      <div className="max-w-md w-full mx-auto my-8 px-4">
        <Card padding={6} elevation="low">
          <div className="flex flex-col items-center gap-3 py-4 text-center">
            <h1 className="font-display font-semibold text-xl text-[var(--color-text-primary)] tracking-tight">
              {t('confirmEmail.changed')}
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
        <div className="flex flex-col items-center gap-3 py-4 text-center">
          <h1 className="font-display font-semibold text-xl text-[var(--color-text-primary)] tracking-tight">
            {t('confirmEmail.invalid')}
          </h1>
          <p className="text-sm text-[var(--color-text-secondary)] leading-relaxed">
            {errorCode === 'NETWORK'
              ? t('confirmEmail.networkError')
              : errorCode
                ? translateApiError(errorCode)
                : t('confirmEmail.invalidDefault')}
          </p>
        </div>
      </Card>
    </div>
  );
}
