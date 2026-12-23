import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import {
  ApiDisplayError,
  apiErrorMessage,
  apiFetch,
  apiJson,
  apiResponseError,
  configureApiClient,
  endSession,
  getConfiguredAccessToken,
  prepareTokenAdoption,
  refreshAccessToken,
  resolveApiUrl,
  trackCookieRequest,
} from './apiClient';

describe('apiFetch', () => {
  const apiUrl = 'https://api.example.com';
  let accessToken = 'tok-1';
  const onAuthFailure = vi.fn();
  const setAccessToken = vi.fn((t: string) => {
    accessToken = t;
  });

  beforeEach(() => {
    accessToken = 'tok-1';
    onAuthFailure.mockReset();
    setAccessToken.mockClear();
    configureApiClient({
      apiUrl,
      getAccessToken: () => accessToken,
      setAccessToken,
      onAuthFailure,
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('retries once after 401 with refreshed token', async () => {
    const fetchMock = vi
      .fn()
      // initial request
      .mockResolvedValueOnce(new Response(null, { status: 401 }))
      // refresh
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ access_token: 'tok-2' }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        }),
      )
      // retry
      .mockResolvedValueOnce(new Response(JSON.stringify({ ok: true }), { status: 200 }));

    vi.stubGlobal('fetch', fetchMock);

    const res = await apiFetch(`${apiUrl}/api/migration`, {
      headers: { Authorization: 'Bearer tok-1' },
    });

    expect(res.status).toBe(200);
    expect(setAccessToken).toHaveBeenCalledWith('tok-2');
    expect(fetchMock).toHaveBeenCalledTimes(3);
    const retryInit = fetchMock.mock.calls[2][1] as RequestInit;
    const headers = new Headers(retryInit.headers);
    expect(headers.get('Authorization')).toBe('Bearer tok-2');
    expect(onAuthFailure).not.toHaveBeenCalled();
  });

  it('does not refresh on auth login 401', async () => {
    const fetchMock = vi.fn().mockResolvedValueOnce(new Response(null, { status: 401 }));
    vi.stubGlobal('fetch', fetchMock);

    const res = await apiFetch(`${apiUrl}/api/auth/login`, { method: 'POST' });
    expect(res.status).toBe(401);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(onAuthFailure).not.toHaveBeenCalled();
  });

  it('ignores 401 from foreign origins', async () => {
    const fetchMock = vi.fn().mockResolvedValueOnce(new Response(null, { status: 401 }));
    vi.stubGlobal('fetch', fetchMock);

    const res = await apiFetch('https://evil.example.com/x');
    expect(res.status).toBe(401);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(onAuthFailure).not.toHaveBeenCalled();
  });

  it('does not log out when another request has refreshed the token', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response(null, { status: 401 }))
      .mockRejectedValueOnce(new Error('network unavailable'));
    vi.stubGlobal('fetch', fetchMock);

    const request = apiFetch(`${apiUrl}/api/migration`);
    accessToken = 'tok-2';

    const res = await request;
    expect(res.status).toBe(401);
    expect(onAuthFailure).not.toHaveBeenCalled();
  });

  it('backs off repeated refresh attempts after a refresh failure', async () => {
    const fetchMock = vi
      .fn()
      // First API request and its failed refresh.
      .mockResolvedValueOnce(new Response(null, { status: 401 }))
      .mockResolvedValueOnce(new Response(null, { status: 401 }))
      // Second API request sees the refresh cooldown.
      .mockResolvedValueOnce(new Response(null, { status: 401 }));
    vi.stubGlobal('fetch', fetchMock);

    await apiFetch(`${apiUrl}/api/migration`);
    await apiFetch(`${apiUrl}/api/migration`);

    expect(fetchMock).toHaveBeenCalledTimes(3);
  });

  it('waits for a pending refresh before logout and discards its token', async () => {
    let resolveRefresh!: (response: Response) => void;
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(new Response(null, { status: 401 }))
      .mockImplementationOnce(() => new Promise<Response>((resolve) => { resolveRefresh = resolve; }));
    vi.stubGlobal('fetch', fetchMock);
    const request = apiFetch('/api/migration');
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));

    const revoke = vi.fn(() => Promise.resolve());
    const ending = endSession(revoke);
    await Promise.resolve();
    expect(revoke).not.toHaveBeenCalled();
    await expect(refreshAccessToken()).rejects.toThrow();

    resolveRefresh(new Response(JSON.stringify({ access_token: 'tok-late' })));
    await ending;
    expect((await request).status).toBe(401);
    expect(revoke).toHaveBeenCalledOnce();
    expect(setAccessToken).not.toHaveBeenCalled();
    expect(onAuthFailure).not.toHaveBeenCalled();

    // The next session can refresh straight away.
    fetchMock.mockResolvedValueOnce(new Response(JSON.stringify({ access_token: 'tok-new' })));
    await expect(refreshAccessToken()).resolves.toBe('tok-new');
  });

  it('aborts a hanging refresh before logout and ignores its late result', async () => {
    vi.useFakeTimers();
    try {
      let resolveRefresh!: (response: Response) => void;
      const fetchMock = vi.fn<typeof fetch>(() => new Promise<Response>((resolve) => { resolveRefresh = resolve; }));
      vi.stubGlobal('fetch', fetchMock);
      const refresh = refreshAccessToken();
      const outcome = expect(refresh).rejects.toThrow();
      const revoke = vi.fn(() => {
        expect(fetchMock.mock.calls[0][1]?.signal?.aborted).toBe(true);
        return Promise.resolve();
      });
      const ending = endSession(revoke);
      await vi.advanceTimersByTimeAsync(5000);
      await ending;
      expect(revoke).toHaveBeenCalledOnce();

      resolveRefresh(new Response(JSON.stringify({ access_token: 'tok-late' })));
      await outcome;
      expect(setAccessToken).not.toHaveBeenCalled();
    } finally {
      vi.useRealTimers();
    }
  });

  it('aborts a logout request that never gets an answer', async () => {
    vi.useFakeTimers();
    try {
      const ending = endSession((signal) => new Promise<void>((_resolve, reject) => {
        signal.addEventListener('abort', () => reject(new Error('aborted')));
      }));
      const outcome = expect(ending).rejects.toThrow('aborted');
      await vi.advanceTimersByTimeAsync(5000);
      await outcome;
    } finally {
      vi.useRealTimers();
    }
  });

  it('does not replay a request from an ended session in the next one', async () => {
    let resolveRequest!: (response: Response) => void;
    const fetchMock = vi.fn(() => new Promise<Response>((resolve) => { resolveRequest = resolve; }));
    vi.stubGlobal('fetch', fetchMock);
    const request = apiFetch('/api/migration', { method: 'POST' });
    await endSession(() => Promise.resolve());
    accessToken = 'next-user';

    resolveRequest(new Response(null, { status: 401 }));
    expect((await request).status).toBe(401);
    expect(fetchMock).toHaveBeenCalledOnce();
    expect(accessToken).toBe('next-user');
    expect(onAuthFailure).not.toHaveBeenCalled();
  });

  it('waits for other cookie-replacing requests on logout and drops their token', async () => {
    let resolveChange!: () => void;
    const adopt = prepareTokenAdoption();
    const change = trackCookieRequest(() => new Promise<void>((resolve) => { resolveChange = resolve; }));
    const revoke = vi.fn(() => Promise.resolve());
    const ending = endSession(revoke);
    await Promise.resolve();
    expect(revoke).not.toHaveBeenCalled();

    // One started while logout runs must not reach the server.
    await trackCookieRequest((signal) => {
      expect(signal.aborted).toBe(true);
      return Promise.resolve();
    });

    resolveChange();
    await change;
    adopt('tok-late');
    await ending;
    expect(revoke).toHaveBeenCalledOnce();
    expect(setAccessToken).not.toHaveBeenCalled();
    prepareTokenAdoption()('tok-current');
    expect(setAccessToken).toHaveBeenCalledWith('tok-current');
  });

  it('exposes configured access token, relative URL resolution, and single-flight refreshAccessToken', async () => {
    expect(getConfiguredAccessToken()).toBe('tok-1');
    expect(resolveApiUrl('/api/files/content')).toBe('https://api.example.com/api/files/content');
    expect(resolveApiUrl('https://other.example.com/x')).toBe('https://other.example.com/x');

    const fetchMock = vi.fn().mockResolvedValueOnce(
      new Response(JSON.stringify({ access_token: 'tok-refreshed' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
    );
    vi.stubGlobal('fetch', fetchMock);

    const [a, b] = await Promise.all([refreshAccessToken(), refreshAccessToken()]);
    expect(a).toBe('tok-refreshed');
    expect(b).toBe('tok-refreshed');
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock).toHaveBeenCalledWith('https://api.example.com/api/auth/refresh', {
      method: 'POST',
      credentials: 'include',
      signal: expect.any(AbortSignal),
    });
    expect(setAccessToken).toHaveBeenCalledWith('tok-refreshed');
  });
});

describe('apiJson', () => {
  beforeEach(() => {
    configureApiClient({
      apiUrl: 'https://api.example.com',
      getAccessToken: () => 'token',
      setAccessToken: vi.fn(),
      onAuthFailure: vi.fn(),
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it.each([
    ['a JSON error code', new Response(JSON.stringify({ error_code: 'FORBIDDEN' }), { status: 403 }), 'FORBIDDEN'],
    ['a malformed error body', new Response('not json', { status: 403 }), 'UNKNOWN'],
  ])('preserves %s on a non-2xx response', async (_name, response, errorCode) => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(response));

    const result = await apiJson('/api/sync');

    expect(result).toMatchObject({ ok: false, status: 403, errorCode, networkError: false });
    if (result.ok === false) {
      expect(apiErrorMessage(result, (code) => `translated:${code}`, 'network fallback')).toBe(`translated:${errorCode}`);
    }
  });

  it('returns a contextual fallback for network failures', async () => {
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('Failed to fetch')));

    const result = await apiJson('/api/sync');

    expect(result).toMatchObject({ ok: false, status: 0, networkError: true });
    if (result.ok === false) {
      expect(apiErrorMessage(result, (code) => `translated:${code}`, 'network fallback')).toBe('network fallback');
    }
  });

  it('normalizes failed binary-endpoint responses without reading a success body', async () => {
    const result = await apiResponseError(new Response(JSON.stringify({ error_code: 'FORBIDDEN' }), { status: 403 }));

    expect(result).toMatchObject({ ok: false, status: 403, errorCode: 'FORBIDDEN', networkError: false });
  });

  it('marks locally translated API messages as safe for display', () => {
    const error = new ApiDisplayError('Access forbidden.');

    expect(error).toBeInstanceOf(Error);
    expect(error.name).toBe('ApiDisplayError');
  });
});
