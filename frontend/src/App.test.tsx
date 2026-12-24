import { act, StrictMode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from './i18n';
import App from './App';
import { resolveFilePath, type ResolveFilePathResponse } from './api/files';
import { apiJson } from './utils/apiClient';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

vi.mock('./api/files', async () => {
  const actual = await vi.importActual<typeof import('./api/files')>('./api/files');
  return {
    ...actual,
    resolveFilePath: vi.fn(),
    getFileCapabilities: vi.fn(() => Promise.resolve({
      ok: true,
      status: 200,
      data: {
        capabilities: {
          browse: true,
          native_pagination: false,
          download: true,
          upload: true,
          mkdir: false,
          rename: false,
          move: false,
          delete_file: false,
          delete_empty_directory: false,
          delete_recursive_directory: false,
          conflict_skip: true,
          conflict_overwrite: true,
          conflict_overwrite_atomic: false,
          conflict_rename: true,
          native_copy: false,
          range_download: false,
          thumbnails: false,
        },
      },
    })),
    listFileEntries: vi.fn(() => Promise.resolve({
      ok: true,
      status: 200,
      data: { entries: [], next_cursor: null },
    })),
  };
});

vi.mock('./api/profiles', () => ({
  listConnectionProfiles: vi.fn(() => Promise.resolve({
    ok: true,
    status: 200,
    data: {
      profiles: [
        { id: 'profile-a', name: 'Profile A', provider: 'google' },
        { id: 'profile-b', name: 'Profile B', provider: 'dropbox' },
      ],
    },
  })),
}));

vi.mock('./utils/apiClient', async () => {
  const actual = await vi.importActual<typeof import('./utils/apiClient')>('./utils/apiClient');
  return {
    ...actual,
    apiFetch: vi.fn((url) => {
      const path = String(url);
      if (path.endsWith('/api/migrations')) {
        return Promise.resolve(new Response(JSON.stringify([
          {
            id: 'mig-1',
            status: 'COMPLETED',
            source_provider: 'google',
            source_url: 'https://drive.google.com',
            source_profile_id: 'profile-a',
            target_provider: 'dropbox',
            target_url: 'https://dropbox.com',
            target_profile_id: 'profile-b',
            processed_files: 10,
            total_files: 10,
            processed_bytes: 1024,
            total_bytes: 1024,
            selected_paths: ['/FolderA/file.txt'],
            created_at: '2026-01-01T00:00:00Z',
          },
        ])));
      }
      if (path.endsWith('/api/sync-jobs')) {
        return Promise.resolve(new Response(JSON.stringify([])));
      }
      if (path.endsWith('/api/auth/me')) {
        return Promise.resolve(new Response(JSON.stringify({
          id: 'user-1',
          email: 'user@example.com',
          display_name: 'Test User',
          role: 'USER',
          language: 'en',
        })));
      }
      return Promise.resolve(new Response(JSON.stringify({})));
    }),
    apiJson: vi.fn((url) => {
      const path = String(url);
      if (path.endsWith('/api/auth/me')) {
        return Promise.resolve({
          ok: true as const,
          status: 200,
          data: {
            id: 'user-1',
            email: 'user@example.com',
            display_name: 'Test User',
            role: 'USER',
            language: 'en',
          },
        });
      }
      if (path.endsWith('/api/migration')) {
        return Promise.resolve({
          ok: true as const,
          status: 200,
          data: [
            {
              id: 'mig-1',
              status: 'COMPLETED',
              source_provider: 'google',
              source_url: 'https://drive.google.com',
              source_profile_id: 'profile-a',
              target_provider: 'dropbox',
              target_url: 'https://dropbox.com',
              target_profile_id: 'profile-b',
              processed_files: 10,
              total_files: 10,
              processed_bytes: 1024,
              total_bytes: 1024,
              selected_paths: ['/FolderA/file.txt'],
              created_at: '2026-01-01T00:00:00Z',
            },
          ],
        });
      }
      if (path.endsWith('/api/sync')) {
        return Promise.resolve({ ok: true as const, status: 200, data: [] });
      }
      return Promise.resolve({ ok: true as const, status: 200, data: [] });
    }),
  };
});

vi.mock('./utils/sse', () => ({
  connectSseLoop: vi.fn(() => new Promise<void>(() => {})),
}));

type Deferred<T> = {
  promise: Promise<T>;
  resolve: (value: T) => void;
};

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

/** Screens are lazy-loaded, so poll for the condition instead of assuming a fixed import time. */
async function waitUntil(condition: () => boolean): Promise<void> {
  const deadline = Date.now() + 4000;
  while (!condition() && Date.now() < deadline) {
    await act(async () => {
      await new Promise((r) => setTimeout(r, 15));
    });
  }
}

describe('App openFileManagerAtPath race condition', () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    localStorage.setItem('has_session', 'true');
    vi.stubGlobal('fetch', vi.fn((url) => {
      const path = String(url);
      if (path.endsWith('/api/auth/refresh')) {
        return Promise.resolve(new Response(JSON.stringify({ access_token: 'fake-jwt' })));
      }
      if (path.endsWith('/api/settings')) {
        return Promise.resolve(new Response(JSON.stringify({ local_storage_enabled: true, oauth_providers: {} })));
      }
      return Promise.resolve(new Response(JSON.stringify({})));
    }));
    // Never run the idle prefetch: its imports could outlive the test and fail the run at teardown.
    vi.stubGlobal('requestIdleCallback', vi.fn(() => 1));
    vi.stubGlobal('cancelIdleCallback', vi.fn());
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root?.unmount());
    container?.remove();
    localStorage.clear();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('ignores late resolve response of A after quick selection B has succeeded', async () => {
    const deferredA = deferred<{ ok: true; status: 200; data: ResolveFilePathResponse }>();

    vi.mocked(resolveFilePath).mockImplementation((profileId, _path, signal) => {
      if (profileId === 'profile-a') {
        return new Promise((resolve) => {
          deferredA.promise.then(resolve);
          signal?.addEventListener('abort', () => {
            // Signal was aborted as expected when B started
          });
        });
      }
      if (profileId === 'profile-b') {
        return Promise.resolve({
          ok: true as const,
          status: 200,
          data: {
            ref: 'ref-b',
            breadcrumbs: [{ ref: 'ref-b', name: 'FolderB' }],
            fallback: false,
          },
        });
      }
      return Promise.resolve({
        ok: false as const,
        status: 404,
        errorCode: 'NOT_FOUND',
        networkError: false,
      });
    });

    await act(async () => {
      root.render(<App />);
      await Promise.resolve();
    });

    // Wait for auth initialization to complete and render MigrationsDashboard (overview)
    const findButtonA = () => container.querySelector<HTMLButtonElement>(`button[aria-label="${i18n.t('files.openSource')}"]`);
    await waitUntil(() => findButtonA() !== null);

    // Find the quick-access buttons for profile-a (source) and profile-b (target)
    const buttonA = findButtonA();
    const buttonB = container.querySelector<HTMLButtonElement>(`button[aria-label="${i18n.t('files.openTarget')}"]`);

    expect(buttonA).not.toBeNull();
    expect(buttonB).not.toBeNull();

    // 1. Click button A -> opens FileManager for profile-a, which starts slow resolve request A
    await act(async () => {
      buttonA?.click();
      await Promise.resolve();
    });

    // Wait for FileManager to mount and start resolving profile-a
    const findProfileBButton = () => Array.from(container.querySelectorAll<HTMLButtonElement>('aside button'))
      .find((button) => button.textContent?.includes('Profile B'));
    const requestAStarted = () => vi.mocked(resolveFilePath).mock.calls.some(([profileId]) => profileId === 'profile-a');
    await waitUntil(() => requestAStarted() && findProfileBButton() !== undefined);
    expect(requestAStarted()).toBe(true);

    // 2. Switch to Profile B in the FileManager sidebar while request A is still pending
    const profileBButton = findProfileBButton();
    expect(profileBButton).not.toBeUndefined();

    await act(async () => {
      profileBButton?.click();
      await Promise.resolve();
    });

    // Wait for the async profile switch
    await waitUntil(() => container.querySelector('[aria-current="page"]')?.textContent?.includes('Profile B') ?? false);

    // Verify we navigated to FileManager with profile-b active
    const profileBItem = container.querySelector('[aria-current="page"]');
    expect(profileBItem).not.toBeNull();
    expect(profileBItem?.textContent).toContain('Profile B');

    // 3. Now resolve the slow request A
    await act(async () => {
      deferredA.resolve({
        ok: true as const,
        status: 200,
        data: {
          ref: 'ref-a',
          breadcrumbs: [{ ref: 'ref-a', name: 'FolderA' }],
          fallback: false,
        },
      });
      await Promise.resolve();
    });

    // Fixed settling time on purpose: nothing should change, so there is no condition to wait for.
    for (let i = 0; i < 10; i++) {
      await act(async () => {
        await new Promise((r) => setTimeout(r, 25));
      });
    }

    // 4. Verify we are STILL on profile-b and NOT reverted to profile-a
    const profileItemAfterLateResolve = container.querySelector('[aria-current="page"]');
    expect(profileItemAfterLateResolve).not.toBeNull();
    expect(profileItemAfterLateResolve?.textContent).toContain('Profile B');
  }, 15000);
});

describe('App one-time token links', () => {
  let container: HTMLDivElement;
  let root: Root;

  const callsTo = (path: string) => vi.mocked(apiJson).mock.calls.filter(([url]) => String(url).endsWith(path));

  async function renderAt(url: string): Promise<void> {
    window.history.replaceState(null, '', url);
    await act(async () => {
      root.render(<StrictMode><App /></StrictMode>);
      await Promise.resolve();
    });
  }

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    localStorage.clear();
    vi.mocked(apiJson).mockClear();
    vi.stubGlobal('fetch', vi.fn(() => Promise.resolve(new Response('{}'))));
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
    localStorage.clear();
    window.history.replaceState(null, '', '/');
    vi.unstubAllGlobals();
  });

  it('strips the reset token from the URL on load and still completes the reset', async () => {
    await renderAt('/?reset-token=reset-secret');
    expect(window.location.href).not.toContain('reset-secret');

    const passwordInputs = () => container.querySelectorAll<HTMLInputElement>('input[autocomplete="new-password"]');
    await waitUntil(() => passwordInputs().length === 2);
    const setValue = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!;
    await act(async () => {
      passwordInputs().forEach((input) => {
        setValue.call(input, 'BrandNewPassword-456');
        input.dispatchEvent(new Event('input', { bubbles: true }));
      });
    });
    await act(async () => { passwordInputs()[0].form?.requestSubmit(); });

    const calls = callsTo('/api/auth/reset-password');
    expect(calls).toHaveLength(1);
    expect(String(calls[0][1]?.body)).toContain('reset-secret');
    await waitUntil(() => container.querySelector('#auth-email') !== null);
    expect(container.querySelector('#auth-email')).not.toBeNull();
  }, 15000);

  it('keeps the reset flow across a reload and drops the token when it is left', async () => {
    await renderAt('/?reset-token=reset-secret');
    act(() => root.unmount());
    root = createRoot(container);
    await act(async () => { root.render(<StrictMode><App /></StrictMode>); });
    await waitUntil(() => container.querySelector('input[autocomplete="new-password"]') !== null);
    expect(container.querySelector('input[autocomplete="new-password"]')).not.toBeNull();
    expect(window.location.href).not.toContain('reset-secret');

    await act(async () => { container.querySelector<HTMLButtonElement>('header button')?.click(); });
    expect(JSON.stringify(window.history.state)).not.toContain('reset-secret');
  }, 15000);

  it.each([
    { status: 0, networkError: true },
    { status: 502, errorCode: 'UNKNOWN', networkError: false },
  ])('offers a retry when confirming fails with status $status', async (failure) => {
    // StrictMode runs the confirm effect twice, so fail both initial attempts.
    vi.mocked(apiJson).mockImplementation((url) => Promise.resolve(
      String(url).endsWith('/confirm-email-change')
        ? { ok: false as const, ...failure }
        : { ok: true as const, status: 200, data: [] },
    ) as ReturnType<typeof apiJson>);
    await renderAt('/?email-change-token=email-secret');
    const retryButton = () => Array.from(container.querySelectorAll('button'))
      .find((button) => button.textContent?.includes(i18n.t('common.retry')));
    await waitUntil(() => retryButton() !== undefined);
    expect(container.textContent).not.toContain(i18n.t('confirmEmail.invalid'));

    vi.mocked(apiJson).mockImplementation(() => Promise.resolve({ ok: true, status: 200, data: [] }) as ReturnType<typeof apiJson>);
    await act(async () => { retryButton()?.click(); });
    await waitUntil(() => container.textContent?.includes(i18n.t('confirmEmail.changed')) ?? false);
    expect(container.textContent).toContain(i18n.t('confirmEmail.changed'));
    expect(String(callsTo('/api/auth/confirm-email-change').at(-1)?.[1]?.body)).toContain('email-secret');
  }, 15000);

  it('says the change is probably done when a retry finds the link already used', async () => {
    let failure: object = { status: 504, errorCode: 'UNKNOWN', networkError: false };
    vi.mocked(apiJson).mockImplementation((url) => Promise.resolve(
      String(url).endsWith('/confirm-email-change')
        ? { ok: false as const, ...failure }
        : { ok: true as const, status: 200, data: [] },
    ) as ReturnType<typeof apiJson>);
    const button = (key: string) => Array.from(container.querySelectorAll('button'))
      .find((candidate) => candidate.textContent?.includes(i18n.t(key)));
    await renderAt('/?email-change-token=email-secret');
    await waitUntil(() => button('common.retry') !== undefined);
    expect(container.textContent).toContain(i18n.t('confirmEmail.unknown'));

    failure = { status: 400, errorCode: 'EMAIL_CHANGE_TOKEN_INVALID', networkError: false };
    await act(async () => { button('common.retry')?.click(); });
    await waitUntil(() => container.textContent?.includes(i18n.t('confirmEmail.probablyDone')) ?? false);
    expect(container.textContent).toContain(i18n.t('confirmEmail.probablyDone'));
    expect(button('common.retry')).toBeUndefined();

    await act(async () => { button('auth.backToLogin')?.click(); });
    await waitUntil(() => container.querySelector('#auth-email') !== null);
    expect(container.querySelector('#auth-email')).not.toBeNull();
    vi.mocked(apiJson).mockImplementation(() => Promise.resolve({ ok: true, status: 200, data: [] }) as ReturnType<typeof apiJson>);
  }, 15000);

  it('asks for the other confirmation without logging out while the change is pending', async () => {
    vi.mocked(apiJson).mockImplementation((url) => Promise.resolve(
      { ok: true, status: 200, data: String(url).endsWith('/confirm-email-change') ? { completed: false } : [] },
    ) as ReturnType<typeof apiJson>);
    await renderAt('/?email-change-token=email-secret');
    await waitUntil(() => container.textContent?.includes(i18n.t('confirmEmail.pending')) ?? false);
    expect(container.textContent).toContain(i18n.t('confirmEmail.pendingHint'));

    // Longer than the redirect that follows a completed change.
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 2200)); });
    expect(container.textContent).toContain(i18n.t('confirmEmail.pending'));
    expect(container.querySelector('#auth-email')).toBeNull();
    vi.mocked(apiJson).mockImplementation(() => Promise.resolve({ ok: true, status: 200, data: [] }) as ReturnType<typeof apiJson>);
  }, 15000);

  it('strips the email-change token from the URL on load and still confirms the change', async () => {
    await renderAt('/?email-change-token=email-secret');
    expect(window.location.href).not.toContain('email-secret');

    await waitUntil(() => container.querySelector('#auth-email') !== null);
    expect(container.querySelector('#auth-email')).not.toBeNull();
    const calls = callsTo('/api/auth/confirm-email-change');
    expect(calls.length).toBeGreaterThan(0);
    calls.forEach(([, init]) => expect(String(init?.body)).toContain('email-secret'));
  }, 15000);
});

describe('App two-factor notice', () => {
  it('asks a user whose authenticator app no longer works to set up 2FA again', async () => {
    await i18n.changeLanguage('en');
    localStorage.setItem('has_session', 'true');
    vi.stubGlobal('fetch', vi.fn(() => Promise.resolve(new Response(JSON.stringify({ access_token: 'fake-jwt' })))));
    vi.stubGlobal('requestIdleCallback', vi.fn(() => 1));
    vi.stubGlobal('cancelIdleCallback', vi.fn());
    const respond = vi.mocked(apiJson).getMockImplementation()!;
    vi.mocked(apiJson).mockImplementation((url, init) => (
      String(url).endsWith('/api/auth/me')
        ? Promise.resolve({ ok: true, status: 200, data: { id: 'user-1', role: 'USER', totp_enabled: true, totp_setup_required: true } })
        : respond(url, init)
    ));
    const container = document.createElement('div');
    document.body.append(container);
    const root = createRoot(container);
    try {
      await act(async () => { root.render(<App />); });
      await waitUntil(() => container.textContent!.includes(i18n.t('auth.totpSetupRequired')));
      expect(container.textContent).toContain(i18n.t('auth.totpSetupRequired'));

      const open = Array.from(container.querySelectorAll('button')).find((b) => b.textContent === i18n.t('auth.totpOpenSettings'))!;
      await act(async () => { open.click(); });
      await waitUntil(() => container.querySelector('#settings-tab-account') !== null);
      expect(container.querySelector('#settings-tab-account')).not.toBeNull();
    } finally {
      act(() => root.unmount());
      container.remove();
      localStorage.clear();
      vi.mocked(apiJson).mockImplementation(respond);
      vi.unstubAllGlobals();
    }
  });
});
