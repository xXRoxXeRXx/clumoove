const AUTH_FAILURE_PATTERN = /authentication failed|oauth token refresh failed|IMAP_AUTH_FAILED/i;

export const isAuthFailureError = (message?: string | null): boolean =>
  AUTH_FAILURE_PATTERN.test(message ?? '');
