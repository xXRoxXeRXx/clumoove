// Scoped API client with single-flight 401 refresh.
// Replaces the previous window.fetch monkey-patch so only our API origin is
// intercepted, auth endpoints never re-enter refresh, and a failed replay
// logs the user out exactly once.

export type ApiClientConfig = {
  apiUrl: string;
  getAccessToken: () => string;
  setAccessToken: (token: string) => void;
  onAuthFailure: () => void;
};

const AUTH_PATH_MARKERS = [
  '/api/auth/login',
  '/api/auth/register',
  '/api/auth/refresh',
  '/api/auth/totp',
  '/api/auth/setup-admin',
  '/api/auth/forgot-password',
  '/api/auth/reset-password',
  '/api/auth/confirm-email-change',
  '/api/auth/password-reset-available',
  '/api/auth/email-change-available',
];

let clientConfig: ApiClientConfig | null = null;
let refreshPromise: Promise<string> | null = null;
let refreshFailureUntil = 0;
const REFRESH_FAILURE_COOLDOWN_MS = 5000;
const LOGOUT_WAIT_MS = 5000;
const LOGOUT_REQUEST_TIMEOUT_MS = 5000;
// Bumped on logout so a refresh started before it can no longer restore the session.
let sessionGeneration = 0;
let sessionEnding = false;

export function configureApiClient(cfg: ApiClientConfig): void {
  clientConfig = cfg;
  refreshFailureUntil = 0;
}

export function getConfiguredApiUrl(): string {
  return clientConfig?.apiUrl ?? '';
}

export function getConfiguredAccessToken(): string {
  return clientConfig?.getAccessToken() ?? '';
}

/**
 * Call before a request that reissues the access token. The returned function
 * stores the new token unless the session has ended in the meantime.
 */
export function prepareTokenAdoption(): (token: string) => void {
  const generation = sessionGeneration;
  return (token) => {
    if (generation === sessionGeneration) clientConfig?.setAccessToken(token);
  };
}

type CookieRequest = { controller: AbortController; settled: Promise<void> };
const cookieRequests = new Set<CookieRequest>();

/**
 * Runs a request whose response replaces the refresh cookie. Logout waits for
 * it and aborts it if it takes too long, so it cannot set a cookie afterwards.
 */
export function trackCookieRequest<T>(run: (signal: AbortSignal) => Promise<T>): Promise<T> {
  const controller = new AbortController();
  if (sessionEnding) controller.abort();
  const result = run(controller.signal);
  const request: CookieRequest = {
    controller,
    settled: result.then(() => undefined, () => undefined),
  };
  cookieRequests.add(request);
  void request.settled.then(() => cookieRequests.delete(request));
  return result;
}

export function resolveApiUrl(input: string): string {
  if (!clientConfig) return input;
  if (input.startsWith('http://') || input.startsWith('https://')) return input;
  const base = clientConfig.apiUrl.replace(/\/$/, '');
  const path = input.startsWith('/') ? input : `/${input}`;
  return `${base}${path}`;
}

function isOurApiUrl(url: string): boolean {
  if (!clientConfig) return false;
  try {
    const base = new URL(clientConfig.apiUrl, window.location.origin);
    const u = new URL(url, window.location.origin);
    return u.origin === base.origin;
  } catch {
    return false;
  }
}

function isAuthEndpoint(url: string): boolean {
  try {
    const path = new URL(url, window.location.origin).pathname;
    return AUTH_PATH_MARKERS.some((m) => path === m || path.endsWith(m));
  } catch {
    return AUTH_PATH_MARKERS.some((m) => url.includes(m));
  }
}

export async function refreshAccessToken(): Promise<string> {
  if (!clientConfig) throw new Error('api client not configured');
  if (sessionEnding) throw new Error('Session is ending');
  if (!refreshPromise) {
    if (Date.now() < refreshFailureUntil) {
      throw new Error('Silent refresh is cooling down');
    }
    const cfg = clientConfig;
    const generation = sessionGeneration;
    const pending = trackCookieRequest(async (signal) => {
      try {
        const res = await fetch(`${cfg.apiUrl}/api/auth/refresh`, {
          method: 'POST',
          credentials: 'include',
          signal,
        });
        if (!res.ok) {
          throw new Error('Silent refresh failed');
        }
        const data = (await res.json()) as { access_token?: string };
        if (!data.access_token) {
          throw new Error('Silent refresh failed');
        }
        if (generation !== sessionGeneration) {
          throw new Error('Session ended during refresh');
        }
        cfg.setAccessToken(data.access_token);
        refreshFailureUntil = 0;
        return data.access_token;
      } catch (error) {
        if (generation === sessionGeneration) {
          refreshFailureUntil = Date.now() + REFRESH_FAILURE_COOLDOWN_MS;
        }
        throw error;
      }
    }).finally(() => {
      if (refreshPromise === pending) refreshPromise = null;
    });
    refreshPromise = pending;
  }
  return refreshPromise;
}

/**
 * Runs the logout request so that nothing can restore the session after it.
 * Pending requests that replace the refresh cookie finish first, so logout
 * revokes the current token. Both that wait and the logout request itself are
 * bounded, so a hanging server cannot block signing out.
 */
export async function endSession(revoke: (signal: AbortSignal) => Promise<void>): Promise<void> {
  sessionGeneration += 1;
  sessionEnding = true;
  const pending = refreshPromise;
  try {
    if (cookieRequests.size > 0) {
      const requests = Array.from(cookieRequests);
      let timer: ReturnType<typeof setTimeout> | undefined;
      await Promise.race([
        Promise.all(requests.map((request) => request.settled)),
        new Promise<void>((resolve) => { timer = setTimeout(resolve, LOGOUT_WAIT_MS); }),
      ]);
      clearTimeout(timer);
      requests.forEach((request) => request.controller.abort());
    }
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), LOGOUT_REQUEST_TIMEOUT_MS);
    try {
      await revoke(controller.signal);
    } finally {
      clearTimeout(timeout);
    }
  } finally {
    // A refresh that outlasted the wait must not be joined by the next session.
    if (refreshPromise === pending) refreshPromise = null;
    sessionEnding = false;
  }
}

function buildHeaders(init: RequestInit | undefined, token: string | undefined): Headers {
  const headers = new Headers(init?.headers);
  if (token && !headers.has('Authorization')) {
    headers.set('Authorization', `Bearer ${token}`);
  }
  return headers;
}

/**
 * Fetch against the configured API. On 401 (non-auth routes), performs a
 * single-flight cookie refresh and retries the request once with the new token.
 */
export async function apiFetch(input: string, init: RequestInit = {}): Promise<Response> {
  const url = resolveApiUrl(input);
  const cfg = clientConfig;

  if (!cfg || !isOurApiUrl(url)) {
    return fetch(url, init);
  }

  const generation = sessionGeneration;
  const token = cfg.getAccessToken();
  const headers = buildHeaders(init, token || undefined);
  const baseInit: RequestInit = {
    ...init,
    headers,
    credentials: init.credentials ?? 'include',
  };

  const response = await fetch(url, baseInit);

  if (response.status !== 401 || isAuthEndpoint(url)) {
    return response;
  }
  // Never replay a request in a session other than the one that sent it.
  if (generation !== sessionGeneration) return response;

  try {
    const newToken = await refreshAccessToken();
    if (generation !== sessionGeneration) return response;
    const retryHeaders = buildHeaders(init, newToken);
    // Force the refreshed bearer even if the caller supplied a stale one.
    retryHeaders.set('Authorization', `Bearer ${newToken}`);
    const retry = await fetch(url, {
      ...init,
      headers: retryHeaders,
      credentials: init.credentials ?? 'include',
    });
    if (retry.status === 401 && cfg.getAccessToken() === newToken) {
      cfg.onAuthFailure();
    }
    return retry;
  } catch {
    // A different request may have refreshed the session while this request
    // was in flight. Only clear the session if this request still owns its token.
    // After a logout there is nothing left to clear, and a new session may exist.
    if (generation === sessionGeneration && cfg.getAccessToken() === token) {
      cfg.onAuthFailure();
    }
    return response;
  }
}

export type ApiJsonSuccess<T> = {
  ok: true;
  status: number;
  data: T;
};

export type ApiJsonFailure<T> = {
  ok: false;
  status: number;
  data?: T;
  errorCode?: string;
  retryAfter?: string;
  networkError: boolean;
};

export type ApiJsonResult<T> = ApiJsonSuccess<T> | ApiJsonFailure<T>;

type ApiErrorTranslator = (code?: string | null) => string;

/** An error whose message is safe to display because it was locally translated. */
export class ApiDisplayError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'ApiDisplayError';
  }
}

/**
 * Converts a failed JSON request to display text without exposing response
 * bodies. Network failures keep the caller's contextual fallback; API error
 * codes are always translated through the central error-code catalog.
 */
export function apiErrorMessage<T>(
  result: ApiJsonFailure<T>,
  translateApiError: ApiErrorTranslator,
  fallback: string,
): string {
  if (result.networkError) return fallback;
  return translateApiError(result.errorCode);
}

function unknownApiJsonFailure<T>(status: number, retryAfter?: string): ApiJsonFailure<T> {
  return {
    ok: false,
    status,
    errorCode: 'UNKNOWN',
    ...(retryAfter !== undefined ? { retryAfter } : {}),
    networkError: false,
  };
}

function errorCodeFromData(data: unknown): string {
  if (typeof data !== 'object' || data === null || !('error_code' in data)) {
    return 'UNKNOWN';
  }

  return typeof data.error_code === 'string' ? data.error_code : 'UNKNOWN';
}

/**
 * Reads a failed response once and normalizes its machine-readable error code.
 * Use this for non-JSON success endpoints such as downloads.
 */
export async function apiResponseError<T = Record<string, unknown>>(
  response: Response,
): Promise<ApiJsonFailure<T> | null> {
  if (response.ok) return null;

  const retryAfterHeader = response.headers.get('Retry-After');
  const retryAfter = retryAfterHeader !== null ? retryAfterHeader : undefined;

  const responseBody = await response.text().catch(() => null);
  if (responseBody === null || responseBody === '') {
    return unknownApiJsonFailure<T>(response.status, retryAfter);
  }

  let data: T;
  try {
    data = JSON.parse(responseBody) as T;
  } catch {
    return unknownApiJsonFailure<T>(response.status, retryAfter);
  }

  const errorCode = errorCodeFromData(data);
  return {
    ok: false,
    status: response.status,
    data,
    errorCode,
    ...(retryAfter !== undefined ? { retryAfter } : {}),
    networkError: false,
  };
}

export async function apiJson<T = Record<string, unknown>>(
  input: string,
  init?: RequestInit,
): Promise<ApiJsonResult<T>> {
  let res: Response;
  try {
    res = await apiFetch(input, init);
  } catch {
    return { ok: false, status: 0, networkError: true };
  }

  const responseError = await apiResponseError<T>(res);
  if (responseError) return responseError;

  const body = await res.text().catch(() => null);
  if (body === null) {
    return unknownApiJsonFailure<T>(res.status);
  }
  if (body === '') {
    return { ok: true, status: res.status, data: undefined as unknown as T };
  }

  let data: T;
  try {
    data = JSON.parse(body) as T;
  } catch {
    return unknownApiJsonFailure<T>(res.status);
  }

  return { ok: true, status: res.status, data };
}
