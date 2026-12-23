import { useEffect, useRef, useState } from 'react';
import type { ApiJsonFailure, ApiJsonResult, ApiJsonSuccess } from '../utils/apiClient';
import { useApiError } from '../utils/apiError';

// Errors that the passphrase field explains itself.
const PASSPHRASE_ERRORS = ['BACKUP_PASSPHRASE_REQUIRED', 'BACKUP_PASSPHRASE_WRONG'];

/**
 * Holds an existing passphrase and the errors of a request that checks it. Spread `field` into a `PassphraseField`.
 * Its own errors are shown and focused there; all others, or all while there is no field, are in `error`.
 */
export function usePassphraseRequest() {
  const translateApiError = useApiError();
  const ref = useRef<HTMLInputElement>(null);
  const [passphrase, setPassphrase] = useState('');
  const [fieldError, setFieldError] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (fieldError) ref.current?.focus();
  }, [fieldError]);

  /** Returns the successful response, or null after a failure. */
  const send = async <T>(request: () => Promise<ApiJsonResult<T>>, describe: (failure: ApiJsonFailure<T>) => string): Promise<ApiJsonSuccess<T> | null> => {
    setBusy(true);
    setError('');
    setFieldError('');
    try {
      const result = await request();
      if (result.ok !== false) return result;
      if (ref.current && PASSPHRASE_ERRORS.includes(result.errorCode ?? '')) setFieldError(translateApiError(result.errorCode));
      else setError(describe(result));
      return null;
    } finally {
      setBusy(false);
    }
  };

  /** Forgets the passphrase and all errors. */
  const clear = () => {
    setPassphrase('');
    setFieldError('');
    setError('');
  };

  return {
    passphrase, error, busy, send, clear,
    field: {
      ref,
      value: passphrase,
      error: fieldError,
      disabled: busy,
      onChange: (value: string) => { setPassphrase(value); setFieldError(''); },
    },
  };
}
