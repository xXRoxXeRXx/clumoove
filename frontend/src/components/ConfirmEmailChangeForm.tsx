import { useState, useEffect, useRef } from 'react';
import { useTranslation } from 'react-i18next';
import { Card } from '@astryxdesign/core/Card';
import { Button } from './Button';
import { LoadingIndicator } from './LoadingIndicator';
import { useApiError } from '../utils/apiError';
import { confirmEmailChange } from '../api/auth';

type Failure =
  | { kind: 'rejected'; errorCode: string }
  // Nothing was changed yet, but trying again can work.
  | { kind: 'rate-limited'; errorCode: string }
  // No usable answer: the server may or may not have applied the change.
  | { kind: 'unknown' }
  // The link is used up after an unanswered attempt, so that attempt probably worked.
  | { kind: 'probably-done' };

interface ConfirmEmailChangeFormProps {
  token: string;
  onSuccess: () => void;
}

export function ConfirmEmailChangeForm({ token, onSuccess }: ConfirmEmailChangeFormProps) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const [failure, setFailure] = useState<Failure | null>(null);
  const hadUnknownOutcomeRef = useRef<boolean>(false);
  const [attempt, setAttempt] = useState<number>(0);
  const [loading, setLoading] = useState<boolean>(true);
  const [success, setSuccess] = useState<boolean>(false);
  const [pending, setPending] = useState<boolean>(false);
  const onSuccessRef = useRef(onSuccess);

  useEffect(() => {
    onSuccessRef.current = onSuccess;
  }, [onSuccess]);

  useEffect(() => {
    let cancelled = false;
    let redirectTimer: number | undefined;

    const confirm = async () => {
      setLoading(true);
      setFailure(null);
      try {
        const result = await confirmEmailChange({ token });

        if (result.ok === false) {
          if (cancelled) return;
          const errorCode = result.errorCode || 'UNKNOWN';
          // A proxy reports an unreachable or slow API as 5xx.
          if (result.networkError || result.status >= 500) {
            hadUnknownOutcomeRef.current = true;
            setFailure({ kind: 'unknown' });
          } else if (result.status === 429) {
            setFailure({ kind: 'rate-limited', errorCode });
          } else if (hadUnknownOutcomeRef.current && errorCode === 'EMAIL_CHANGE_TOKEN_INVALID') {
            setFailure({ kind: 'probably-done' });
          } else {
            setFailure({ kind: 'rejected', errorCode });
          }
          return;
        }

        if (cancelled) return;
        // Nothing has changed yet, so the session stays valid and there is no redirect.
        if (result.data?.completed === false) {
          setPending(true);
        } else {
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
  }, [token, attempt]);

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

  if (pending) {
    return (
      <div className="max-w-md w-full mx-auto my-8 px-4">
        <Card padding={6} elevation="low">
          <div className="flex flex-col items-center gap-3 py-4 text-center">
            <h1 className="font-display font-semibold text-xl text-[var(--color-text-primary)] tracking-tight">
              {t('confirmEmail.pending')}
            </h1>
            <p className="text-sm text-[var(--color-text-secondary)] leading-relaxed">
              {t('confirmEmail.pendingHint')}
            </p>
          </div>
        </Card>
      </div>
    );
  }

  const canRetry = failure?.kind === 'unknown' || failure?.kind === 'rate-limited';
  const mayBeDone = failure?.kind === 'unknown' || failure?.kind === 'probably-done';
  const title = {
    rejected: t('confirmEmail.invalid'),
    'rate-limited': t('confirmEmail.failed'),
    unknown: t('confirmEmail.unknown'),
    'probably-done': t('confirmEmail.probablyDone'),
  }[failure?.kind ?? 'rejected'];
  const description = failure?.kind === 'unknown'
    ? t('confirmEmail.unknownHint')
    : failure?.kind === 'probably-done'
      ? t('confirmEmail.probablyDoneHint')
      : failure
        ? translateApiError(failure.errorCode)
        : t('confirmEmail.invalidDefault');

  return (
    <div className="max-w-md w-full mx-auto my-8 px-4">
      <Card padding={6} elevation="low">
        <div className="flex flex-col items-center gap-3 py-4 text-center">
          <h1 className="font-display font-semibold text-xl text-[var(--color-text-primary)] tracking-tight">
            {title}
          </h1>
          <p className="text-sm text-[var(--color-text-secondary)] leading-relaxed">
            {description}
          </p>
          {canRetry && (
            <Button variant="primary" onClick={() => setAttempt((current) => current + 1)}>
              {t('common.retry')}
            </Button>
          )}
          {mayBeDone && (
            <Button variant={canRetry ? 'secondary' : 'primary'} onClick={onSuccess}>
              {t('auth.backToLogin')}
            </Button>
          )}
        </div>
      </Card>
    </div>
  );
}
