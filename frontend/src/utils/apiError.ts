import { useCallback } from 'react';
import { useTranslation } from 'react-i18next';

// translateApiError maps a backend error_code to a localized message.
// The backend sends ONLY the machine-readable code (no curated text); all
// localization happens here. Unknown codes fall back to a generic message.
export const useApiError = () => {
  const { t } = useTranslation();

  // Memoize so the returned function keeps a stable identity across renders.
  // Passing it as a useEffect dependency otherwise re-runs the effect on every
  // render, which for long-lived SSE connections opens a new
  // connection each time and floods the rate limiter.
  return useCallback((code?: string | null): string => {
    if (code) {
      const key = `errors.${code}`;
      const translated = t(key);
      if (translated !== key) return translated;
    }
    return t('errors.UNKNOWN');
  }, [t]);
};

/**
 * Translates the stored error of a job or file. Mail jobs store a machine-readable
 * code there; every other job stores a readable text, which stays unchanged.
 */
export const useStoredError = () => {
  const translateApiError = useApiError();
  return useCallback(
    (message: string): string => (/^[A-Z][A-Z0-9]*(_[A-Z0-9]+)+$/.test(message.trim()) ? translateApiError(message.trim()) : message),
    [translateApiError],
  );
};
