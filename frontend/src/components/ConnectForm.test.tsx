import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import type { CloudFile, MigrationConfig } from '../types';
import { configureApiClient } from '../utils/apiClient';
import { ConnectForm } from './ConnectForm';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

const apiFetch = vi.fn();

const VALID_SFTP_KEY = 'SHA256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU';

function setInputValue(input: HTMLInputElement | HTMLTextAreaElement, value: string) {
  const prototype = Object.getPrototypeOf(input);
  Object.getOwnPropertyDescriptor(prototype, 'value')?.set?.call(input, value);
  input.dispatchEvent(new Event('input', { bubbles: true }));
  input.dispatchEvent(new Event('change', { bubbles: true }));
}

function setSelectValue(select: HTMLSelectElement, value: string) {
  Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, 'value')?.set?.call(select, value);
  select.dispatchEvent(new Event('change', { bubbles: true }));
}

async function flushAsync() {
  for (let i = 0; i < 4; i++) {
    await act(async () => {
      await Promise.resolve();
    });
  }
}

function findButton(container: ParentNode, text: string): HTMLButtonElement | undefined {
  return Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find(
    (button) => button.textContent?.includes(text)
  );
}

function selectProviderRadio(container: ParentNode, label: string) {
  const radio = Array.from(container.querySelectorAll<HTMLButtonElement>('[role="radio"]')).find(
    (button) => button.textContent?.trim() === label
  );
  expect(radio).toBeDefined();
  radio!.click();
}

function dispatchOAuthSuccess(
  popup: Window,
  provider: string,
  overrides: Partial<{
    origin: string;
    token: string;
    refreshToken: string;
    expiresIn: number;
    username: string;
    scopes: string[];
  }> = {},
) {
  window.dispatchEvent(new MessageEvent('message', {
    origin: overrides.origin ?? 'https://api.example.test',
    source: popup,
    data: {
      type: 'oauth-success',
      provider,
      purpose: 'connect',
      token: overrides.token ?? `${provider}-access-token`,
      refreshToken: overrides.refreshToken ?? `${provider}-refresh-token`,
      expiresIn: overrides.expiresIn ?? 3600,
      username: overrides.username ?? `user@${provider}.test`,
      ...(overrides.scopes !== undefined ? { scopes: overrides.scopes } : {}),
    },
  }));
}

function getBearerHeader(init?: RequestInit): string | null {
  return new Headers(init?.headers).get('Authorization');
}

describe('ConnectForm Koofr', () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    vi.stubGlobal('fetch', apiFetch);
    configureApiClient({
      apiUrl: 'https://api.example.test',
      getAccessToken: () => 'jwt-token',
      setAccessToken: vi.fn(),
      onAuthFailure: vi.fn(),
    });
    vi.mocked(apiFetch).mockReset();
    vi.mocked(apiFetch).mockImplementation((url, init) => {
      if (String(url).endsWith('/api/profiles') && (!init?.method || init.method === 'GET')) {
        return Promise.resolve(new Response(JSON.stringify({ profiles: [] })));
      }
      if (String(url).endsWith('/api/migration/connect/test')) {
        return Promise.resolve(new Response(JSON.stringify({ success: true })));
      }
      if (String(url).endsWith('/api/migration/connect')) {
        return Promise.resolve(new Response(JSON.stringify({ success: true, files: [] })));
      }
      if (String(url).endsWith('/api/profiles') && init?.method === 'POST') {
        return Promise.resolve(new Response('{}'));
      }
      throw new Error(`unexpected request ${url}`);
    });

    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<ConnectForm apiUrl="https://api.example.test" onConnectSuccess={vi.fn()} />);
      await Promise.resolve();
    });
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
    vi.unstubAllGlobals();
  });

  it('connects and saves a Koofr profile without a server URL', async () => {
    const sourceKoofr = Array.from(container.querySelectorAll<HTMLButtonElement>('[role="radio"]')).find((button) => button.textContent?.includes('Koofr'))!;
    await act(async () => {
      sourceKoofr.click();
    });

    const link = container.querySelector<HTMLAnchorElement>('a[href="https://app.koofr.net/app/admin/preferences/password"]');
    expect(link?.target).toBe('_blank');
    expect(link?.rel).toBe('noopener noreferrer');
    expect(container.querySelector('#source-username')).not.toBeNull();
    expect(container.querySelector('#source-url')).toBeNull();

    await act(async () => {
      setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'koofr-user');
      setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'source-app-password');
      Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((button) => button.textContent?.includes('Test connection & continue'))!.click();
      await Promise.resolve();
    });

    const targetKoofr = Array.from(container.querySelectorAll<HTMLButtonElement>('[role="radio"]')).find((button) => button.textContent?.includes('Koofr'))!;
    await act(async () => {
      targetKoofr.click();
    });
    await act(async () => {
      setInputValue(container.querySelector<HTMLInputElement>('#target-username')!, 'target-user');
      setInputValue(container.querySelector<HTMLInputElement>('#target-password')!, 'target-app-password');
      container.querySelector<HTMLInputElement>('#saveProfile-target')!.click();
    });
    await act(async () => {
      setInputValue(container.querySelector<HTMLInputElement>('#profileName-target')!, 'Koofr target');
      container.querySelector<HTMLButtonElement>('button[type="submit"]')!.click();
      await Promise.resolve();
      await Promise.resolve();
    });

    const connectCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/migration/connect'))!;
    const connectPayload = JSON.parse(String(connectCall[1]?.body));
    expect(connectPayload).toMatchObject({
      source_url: '', source_username: 'koofr-user', source_password: 'source-app-password',
      target_url: '', target_username: 'target-user', target_password: 'target-app-password',
    });

    const profileCall = vi.mocked(apiFetch).mock.calls.find(([url, init]) => String(url).endsWith('/api/profiles') && init?.method === 'POST')!;
    const profilePayload = JSON.parse(String(profileCall[1]?.body));
    expect(profilePayload).toMatchObject({ provider: 'koofr', url: '', username: 'target-user', password: 'target-app-password' });
  });
});

describe('ConnectForm workflows', () => {
  let container: HTMLDivElement;
  let root: Root;
  let savedProfiles: { id: string; name: string; provider: string }[];
  let onConnectSuccess: ReturnType<typeof vi.fn<(config: MigrationConfig, initialFiles: CloudFile[]) => void>>;
  let onBack: ReturnType<typeof vi.fn<() => void>>;

  function installDefaultApiMock(
    customHandler?: (url: string, init?: RequestInit) => Promise<Response> | null,
  ) {
    vi.mocked(apiFetch).mockImplementation((url, init) => {
      const targetUrl = String(url);
      const custom = customHandler?.(targetUrl, init);
      if (custom) return custom;

      if (targetUrl.endsWith('/api/profiles') && (!init?.method || init.method === 'GET')) {
        return Promise.resolve(new Response(JSON.stringify({ profiles: savedProfiles })));
      }
      if (targetUrl.endsWith('/api/migration/connect/test')) {
        return Promise.resolve(new Response(JSON.stringify({ success: true })));
      }
      if (targetUrl.endsWith('/api/migration/connect')) {
        const files: CloudFile[] = [
          { path: '/docs', name: 'docs', size: 0, is_dir: true, hash: '', last_modified: '2026-01-01T00:00:00Z' },
        ];
        return Promise.resolve(new Response(JSON.stringify({ success: true, files })));
      }
      if (targetUrl.endsWith('/api/profiles') && init?.method === 'POST') {
        return Promise.resolve(new Response(JSON.stringify({ id: 'new-prof' }), { status: 201 }));
      }
      throw new Error(`unexpected request ${targetUrl}`);
    });
  }

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    vi.stubGlobal('fetch', apiFetch);
    configureApiClient({
      apiUrl: 'https://api.example.test',
      getAccessToken: () => 'jwt-token',
      setAccessToken: vi.fn(),
      onAuthFailure: vi.fn(),
    });
    localStorage.clear();
    sessionStorage.clear();
    savedProfiles = [];
    onConnectSuccess = vi.fn<(config: MigrationConfig, initialFiles: CloudFile[]) => void>();
    onBack = vi.fn<() => void>();

    vi.mocked(apiFetch).mockReset();
    installDefaultApiMock();

    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    localStorage.clear();
    sessionStorage.clear();
  });

  async function renderForm(props: Partial<React.ComponentProps<typeof ConnectForm>> = {}) {
    await act(async () => {
      root.render(
        <ConnectForm
          apiUrl="https://api.example.test"
          onConnectSuccess={onConnectSuccess}
          onBack={onBack}
          {...props}
        />
      );
      await Promise.resolve();
    });
    await flushAsync();
  }

  async function clickVerifyAndAdvance() {
    const button = findButton(container, 'Test connection & continue');
    expect(button).toBeDefined();
    await act(async () => {
      button!.click();
      await Promise.resolve();
    });
    await flushAsync();
  }

  async function submitConnectForm() {
    const form = container.querySelector('form');
    expect(form).not.toBeNull();
    await act(async () => {
      form!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await Promise.resolve();
    });
    await flushAsync();
  }

  describe('wizard navigation and provider availability', () => {
    it('gates Immich, Local, and OAuth providers on configuration flags', async () => {
      await renderForm({ localStorageEnabled: false, oauthProviders: {} });
      const defaultLabels = Array.from(container.querySelectorAll<HTMLButtonElement>('[role="radio"]')).map((el) => el.textContent?.trim());
      expect(defaultLabels).not.toContain('Immich');
      expect(defaultLabels).not.toContain('Local');
      expect(defaultLabels).not.toContain('Google');
      expect(defaultLabels).not.toContain('Dropbox');
      expect(defaultLabels).not.toContain('Box');

      await renderForm({ localStorageEnabled: true, oauthProviders: { google: true, onedrive: true } });
      const enabledLabels = Array.from(container.querySelectorAll<HTMLButtonElement>('[role="radio"]')).map((el) => el.textContent?.trim());
      expect(enabledLabels).toContain('Immich');
      expect(enabledLabels).toContain('Local');
      expect(enabledLabels).toContain('Google');
      expect(enabledLabels).toContain('OneDrive Personal');
      expect(enabledLabels).toContain('Microsoft 365');
      expect(enabledLabels).not.toContain('Dropbox');
      expect(enabledLabels).not.toContain('Box');
    });

    it('navigates between step 1, step 2, and onBack, and toggles help guide', async () => {
      await renderForm();

      expect(container.querySelector('h1')?.textContent).toBe('Step 1 of 3: Set source');
      await act(async () => { findButton(container, 'Back')!.click(); });
      expect(onBack).toHaveBeenCalledTimes(1);

      await act(async () => { findButton(container, 'Help guide')!.click(); });
      expect(container.textContent).toContain('Instructions for creating an application password');

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-url')!, 'https://source.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'alice');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'src-pass');
      });
      await clickVerifyAndAdvance();

      expect(container.querySelector('h1')?.textContent).toBe('Step 2 of 3: Set target');

      // Back from step 2 returns to step 1 without invoking onBack
      await act(async () => { findButton(container, 'Back')!.click(); });
      expect(container.querySelector('h1')?.textContent).toBe('Step 1 of 3: Set source');
      expect(onBack).toHaveBeenCalledTimes(1);
    });
  });

  describe('provider validation, testing, and connection submission', () => {
    it('validates missing Nextcloud fields on step 1 and connects step 2 to onConnectSuccess', async () => {
      await renderForm();

      await clickVerifyAndAdvance();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain('Please fill in all fields');
      expect(vi.mocked(apiFetch).mock.calls.some(([url]) => String(url).endsWith('/api/migration/connect/test'))).toBe(false);

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-url')!, 'https://src.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'src-user');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'src-pass');
      });
      await clickVerifyAndAdvance();

      // Target missing fields must block submission
      await submitConnectForm();
      expect(vi.mocked(apiFetch).mock.calls.some(([url]) => String(url).endsWith('/api/migration/connect'))).toBe(false);

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#target-url')!, 'https://dst.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#target-username')!, 'dst-user');
        setInputValue(container.querySelector<HTMLInputElement>('#target-password')!, 'dst-pass');
      });
      await submitConnectForm();

      const testCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/migration/connect/test'))!;
      expect(getBearerHeader(testCall[1])).toBe('Bearer jwt-token');
      expect(JSON.parse(String(testCall[1]?.body))).toEqual({
        source_url: 'https://src.example.com',
        source_username: 'src-user',
        source_password: 'src-pass',
        source_refresh_token: '',
        source_token_expires_in: 0,
        source_provider: 'nextcloud',
        source_profile_id: '',
        role: 'source',
      });

      const connectCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/migration/connect'))!;
      expect(getBearerHeader(connectCall[1])).toBe('Bearer jwt-token');
      expect(JSON.parse(String(connectCall[1]?.body))).toMatchObject({
        source_url: 'https://src.example.com',
        source_username: 'src-user',
        source_password: 'src-pass',
        target_url: 'https://dst.example.com',
        target_username: 'dst-user',
        target_password: 'dst-pass',
        source_provider: 'nextcloud',
        target_provider: 'nextcloud',
      });
      expect(onConnectSuccess).toHaveBeenCalledTimes(1);
      expect(onConnectSuccess.mock.calls[0][1]).toHaveLength(1);
    });

    it('connects OpenCloud, Seafile, WebDAV, and MagentaCLOUD across source and target', async () => {
      await renderForm();

      await act(async () => { selectProviderRadio(container, 'OpenCloud'); });
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-url')!, 'https://oc.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'oc-user');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'oc-pass');
      });
      await clickVerifyAndAdvance();

      await act(async () => { selectProviderRadio(container, 'Seafile'); });
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#target-url')!, 'https://sf.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#target-username')!, 'sf-user');
        setInputValue(container.querySelector<HTMLInputElement>('#target-password')!, 'sf-pass');
      });
      await submitConnectForm();

      let connectCalls = vi.mocked(apiFetch).mock.calls.filter(([url]) => String(url).endsWith('/api/migration/connect'));
      expect(JSON.parse(String(connectCalls[0][1]?.body))).toMatchObject({
        source_provider: 'opencloud',
        source_url: 'https://oc.example.com',
        target_provider: 'seafile',
        target_url: 'https://sf.example.com',
      });

      await act(async () => { findButton(container, 'Back')!.click(); });
      await act(async () => { selectProviderRadio(container, 'WebDAV'); });
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-url')!, 'https://dav.example.com/dav');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'dav-user');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'dav-pass');
      });
      await clickVerifyAndAdvance();

      await act(async () => { selectProviderRadio(container, 'MagentaCLOUD'); });
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#target-username')!, 'mc@t-online.de');
        setInputValue(container.querySelector<HTMLInputElement>('#target-password')!, 'mc-pass');
      });
      await submitConnectForm();

      connectCalls = vi.mocked(apiFetch).mock.calls.filter(([url]) => String(url).endsWith('/api/migration/connect'));
      expect(JSON.parse(String(connectCalls[1][1]?.body))).toMatchObject({
        source_provider: 'webdav',
        source_url: 'https://dav.example.com/dav',
        target_provider: 'magentacloud',
        target_url: '',
        target_username: 'mc@t-online.de',
        target_password: 'mc-pass',
      });
    });

    it('validates and builds SMB URLs on source and target steps', async () => {
      await renderForm();
      await act(async () => { selectProviderRadio(container, 'SMB/CIFS'); });

      await clickVerifyAndAdvance();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain('server address and the name of the share for the source');

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-smb-host')!, '10.0.0.10');
        setInputValue(container.querySelector<HTMLInputElement>('#source-smb-share')!, '/media');
        setInputValue(container.querySelector<HTMLInputElement>('#source-smb-domain')!, 'HOME');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'smb-u');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'smb-p');
      });
      await clickVerifyAndAdvance();

      await act(async () => { selectProviderRadio(container, 'SMB/CIFS'); });
      await submitConnectForm();
      expect(vi.mocked(apiFetch).mock.calls.some(([url]) => String(url).endsWith('/api/migration/connect'))).toBe(false);

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#target-smb-host')!, '10.0.0.20');
        setInputValue(container.querySelector<HTMLInputElement>('#target-smb-port')!, '1445');
        setInputValue(container.querySelector<HTMLInputElement>('#target-smb-share')!, 'backups');
        setInputValue(container.querySelector<HTMLInputElement>('#target-username')!, 'smb-u2');
        setInputValue(container.querySelector<HTMLInputElement>('#target-password')!, 'smb-p2');
      });
      await submitConnectForm();

      const connectCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/migration/connect'))!;
      expect(JSON.parse(String(connectCall[1]?.body))).toMatchObject({
        source_url: 'smb://10.0.0.10:445/media?domain=HOME',
        target_url: 'smb://10.0.0.20:1445/backups',
        source_provider: 'smb',
        target_provider: 'smb',
      });
    });

    it('validates and builds S3 URLs with custom endpoints', async () => {
      await renderForm();
      await act(async () => { selectProviderRadio(container, 'S3'); });

      await clickVerifyAndAdvance();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain('storage folder and the region for the source');

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-s3-bucket')!, 'src-bucket');
        setInputValue(container.querySelector<HTMLInputElement>('#source-s3-region')!, 'eu-west-1');
        setInputValue(container.querySelector<HTMLInputElement>('#source-s3-endpoint')!, 'https://s3.wasabisys.com');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'AKIA1');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'SECRET1');
      });
      await clickVerifyAndAdvance();

      await act(async () => { selectProviderRadio(container, 'S3'); });
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#target-s3-bucket')!, 'dst-bucket');
        setInputValue(container.querySelector<HTMLInputElement>('#target-username')!, 'AKIA2');
        setInputValue(container.querySelector<HTMLInputElement>('#target-password')!, 'SECRET2');
      });
      await submitConnectForm();

      const connectCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/migration/connect'))!;
      expect(JSON.parse(String(connectCall[1]?.body))).toMatchObject({
        source_url: 's3://src-bucket?region=eu-west-1&endpoint=https%3A%2F%2Fs3.wasabisys.com',
        target_url: 's3://dst-bucket?region=us-east-1',
        source_provider: 's3',
        target_provider: 's3',
      });
    });

    it('enforces SFTP host key fingerprint and supports password and SSH key auth', async () => {
      await renderForm();
      await act(async () => { selectProviderRadio(container, 'SFTP'); });

      await clickVerifyAndAdvance();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain('server address for the source');

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-sftp-host')!, 'sftp.src.test');
        setInputValue(container.querySelector<HTMLInputElement>('#source-sftp-hostkey')!, 'SHA256:bad');
      });
      await clickVerifyAndAdvance();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain('host-key fingerprint');

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-sftp-hostkey')!, VALID_SFTP_KEY);
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'sftp-u');
        findButton(container, 'Security key')!.click();
      });
      await clickVerifyAndAdvance();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain('security key for the source');

      await act(async () => {
        setInputValue(container.querySelector<HTMLTextAreaElement>('#source-sftp-privatekey')!, 'PRIVATE-KEY-PEM');
        container.querySelector<HTMLInputElement>('#saveProfile-source')!.click();
      });
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#profileName-source')!, 'Source SFTP Key');
      });
      await clickVerifyAndAdvance();

      await act(async () => { selectProviderRadio(container, 'SFTP'); });
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#target-sftp-host')!, 'sftp.dst.test');
        setInputValue(container.querySelector<HTMLInputElement>('#target-sftp-port')!, '2222');
        setInputValue(container.querySelector<HTMLInputElement>('#target-sftp-hostkey')!, VALID_SFTP_KEY);
        setInputValue(container.querySelector<HTMLInputElement>('#target-username')!, 'sftp-u2');
        setInputValue(container.querySelector<HTMLInputElement>('#target-password')!, 'sftp-pw2');
      });
      await submitConnectForm();

      const connectCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/migration/connect'))!;
      expect(JSON.parse(String(connectCall[1]?.body))).toMatchObject({
        source_url: `sftp://sftp.src.test:22?host_key=${encodeURIComponent(VALID_SFTP_KEY)}`,
        source_password: 'PRIVATE-KEY-PEM',
        target_url: `sftp://sftp.dst.test:2222?host_key=${encodeURIComponent(VALID_SFTP_KEY)}`,
        target_password: 'sftp-pw2',
      });

      // Characterize current saveProfile behavior for SFTP key mode (reads sourcePass, omitting private key)
      const profilePost = vi.mocked(apiFetch).mock.calls.find(([url, init]) => String(url).endsWith('/api/profiles') && init?.method === 'POST')!;
      expect(JSON.parse(String(profilePost[1]?.body))).toEqual({
        name: 'Source SFTP Key',
        provider: 'sftp',
        url: `sftp://sftp.src.test:22?host_key=${encodeURIComponent(VALID_SFTP_KEY)}`,
        username: 'sftp-u',
      });
    });

    it('validates FTPS host/port and builds explicit and implicit FTPS URLs', async () => {
      await renderForm();
      await act(async () => { selectProviderRadio(container, 'FTPS'); });

      await clickVerifyAndAdvance();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain('FTPS server address for the source');

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-ftp-host')!, 'ftp.src.test');
        setInputValue(container.querySelector<HTMLInputElement>('#source-ftp-port')!, '99999');
      });
      await clickVerifyAndAdvance();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain('valid FTPS port');

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-ftp-port')!, '21');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'ftp-u1');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'ftp-p1');
      });
      await clickVerifyAndAdvance();

      await act(async () => { selectProviderRadio(container, 'FTPS'); });
      const targetTlsSelect = container.querySelector<HTMLSelectElement>('#target-ftp-tls-mode')!;
      await act(async () => {
        setSelectValue(targetTlsSelect, 'implicit');
      });
      expect(container.querySelector<HTMLInputElement>('#target-ftp-port')?.value).toBe('990');

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#target-ftp-host')!, 'ftp.dst.test');
        setInputValue(container.querySelector<HTMLInputElement>('#target-username')!, 'ftp-u2');
        setInputValue(container.querySelector<HTMLInputElement>('#target-password')!, 'ftp-p2');
      });
      await submitConnectForm();

      const connectCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/migration/connect'))!;
      expect(JSON.parse(String(connectCall[1]?.body))).toMatchObject({
        source_url: 'ftp://ftp.src.test:21?tls=explicit',
        target_url: 'ftps://ftp.dst.test:990',
      });
    });

    it('supports Immich (API key without username) and Local (no credentials, no save-profile option)', async () => {
      await renderForm({ localStorageEnabled: true });
      await act(async () => { selectProviderRadio(container, 'Immich'); });

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-url')!, 'https://immich.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'immich-secret');
      });
      await clickVerifyAndAdvance();

      await act(async () => { selectProviderRadio(container, 'Local'); });
      expect(container.querySelector('#saveProfile-target')).toBeNull();
      await submitConnectForm();

      const connectCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/migration/connect'))!;
      expect(JSON.parse(String(connectCall[1]?.body))).toMatchObject({
        source_provider: 'immich',
        source_url: 'https://immich.example.com',
        source_username: '',
        source_password: 'immich-secret',
        target_provider: 'local',
        target_url: '',
        target_username: '',
        target_password: '',
      });
    });

    it('handles OAuth popup completion, rejects untrusted origins, supports disconnect, and surfaces blocked popups', async () => {
      const popup = { closed: false, close: vi.fn() } as unknown as Window;
      const openSpy = vi.spyOn(window, 'open').mockReturnValueOnce(null).mockReturnValue(popup);

      await renderForm({ oauthProviders: { google: true, onedrive: true, dropbox: true, hidrive: true } });
      await act(async () => { selectProviderRadio(container, 'Google'); });

      // Popup blocked surfaces localized error
      await act(async () => { findButton(container, 'Connect with Google')!.click(); });
      expect(container.querySelector('[role="alert"]')?.textContent).toBe(
        'Your browser blocked the authorization popup. Allow popups for this site and try again.'
      );

      // Start OAuth popup and verify untrusted origin is ignored
      await act(async () => { findButton(container, 'Connect with Google')!.click(); });
      expect(openSpy).toHaveBeenCalledTimes(2);
      await act(async () => {
        dispatchOAuthSuccess(popup, 'google', {
          origin: 'https://evil.example.test',
          token: 'evil-token',
          username: 'evil@attacker.test',
        });
      });
      expect(container.textContent).not.toContain('evil@attacker.test');

      // Legitimate OAuth callback
      await act(async () => {
        dispatchOAuthSuccess(popup, 'google', {
          token: 'src-oauth-access',
          refreshToken: 'src-oauth-refresh',
          username: 'alice@gmail.com',
        });
      });
      expect(container.textContent).toContain('alice@gmail.com');

      // Disconnecting clears token and blocks advancing
      await act(async () => { findButton(container, 'Disconnect')!.click(); });
      await clickVerifyAndAdvance();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain('Please fill in all fields');

      // Reconnect Google source and connect OneDrive target
      await act(async () => { findButton(container, 'Connect with Google')!.click(); });
      await act(async () => {
        dispatchOAuthSuccess(popup, 'google', {
          token: 'src-oauth-access',
          refreshToken: 'src-oauth-refresh',
          username: 'alice@gmail.com',
        });
      });
      await clickVerifyAndAdvance();

      await act(async () => { selectProviderRadio(container, 'OneDrive Personal'); });
      await act(async () => { findButton(container, 'Connect with OneDrive')!.click(); });
      await act(async () => {
        dispatchOAuthSuccess(popup, 'onedrive', {
          token: 'dst-oauth-access',
          refreshToken: 'dst-oauth-refresh',
          expiresIn: 7200,
          username: 'alice@outlook.com',
        });
      });

      await act(async () => {
        container.querySelector<HTMLInputElement>('#saveProfile-target')!.click();
      });
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#profileName-target')!, 'My OneDrive');
      });
      await submitConnectForm();

      const connectCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/migration/connect'))!;
      expect(JSON.parse(String(connectCall[1]?.body))).toMatchObject({
        source_url: 'https://api.google.com',
        source_username: 'alice@gmail.com',
        source_password: 'src-oauth-access',
        source_refresh_token: 'src-oauth-refresh',
        target_url: 'oauth://onedrive',
        target_username: 'alice@outlook.com',
        target_password: 'dst-oauth-access',
        target_refresh_token: 'dst-oauth-refresh',
      });

      // OAuth profile save sends refresh_token + oauth_user and omits access token password
      const profilePost = vi.mocked(apiFetch).mock.calls.find(([url, init]) => String(url).endsWith('/api/profiles') && init?.method === 'POST')!;
      expect(getBearerHeader(profilePost[1])).toBe('Bearer jwt-token');
      const savedBody = JSON.parse(String(profilePost[1]?.body));
      expect(savedBody).toEqual({
        name: 'My OneDrive',
        provider: 'onedrive',
        url: 'oauth://onedrive',
        username: 'alice@outlook.com',
        refresh_token: 'dst-oauth-refresh',
        oauth_user: 'alice@outlook.com',
      });
      expect('password' in savedBody).toBe(false);
      expect(localStorage.length).toBe(0);
      expect(sessionStorage.length).toBe(0);

      // Dropbox -> HiDrive OAuth pairing
      await act(async () => { findButton(container, 'Back')!.click(); });
      await act(async () => { selectProviderRadio(container, 'Dropbox'); });
      await act(async () => { findButton(container, 'Connect with Dropbox')!.click(); });
      await act(async () => {
        dispatchOAuthSuccess(popup, 'dropbox', { username: 'alice@dropbox.test' });
      });
      await clickVerifyAndAdvance();

      await act(async () => { selectProviderRadio(container, 'HiDrive'); });
      await act(async () => { findButton(container, 'Connect with HiDrive')!.click(); });
      await act(async () => {
        dispatchOAuthSuccess(popup, 'hidrive', { username: 'alice@hidrive.test' });
      });
      await submitConnectForm();

      const oauthConnectCalls = vi.mocked(apiFetch).mock.calls.filter(([url]) => String(url).endsWith('/api/migration/connect'));
      expect(JSON.parse(String(oauthConnectCalls[1][1]?.body))).toMatchObject({
        source_provider: 'dropbox',
        source_url: 'https://api.dropbox.com',
        target_provider: 'hidrive',
        target_url: 'https://api.hidrive.com',
      });
    });

    it('renders matching provider-derived labels for Dropbox, Google, OneDrive, HiDrive, and Box on source and target sides', async () => {
      await renderForm({ oauthProviders: { google: true, onedrive: true, dropbox: true, hidrive: true, box: true } });

      const specs = [
        { radio: 'Dropbox', connectHeading: 'Dropbox Connection', button: 'Connect with Dropbox' },
        { radio: 'Google', connectHeading: 'Google Connection', button: 'Connect with Google' },
        { radio: 'OneDrive Personal', connectHeading: 'OneDrive Connection', button: 'Connect with OneDrive' },
        { radio: 'Microsoft 365', connectHeading: 'Microsoft 365 (OneDrive & Outlook)', button: 'Connect with Microsoft 365' },
        { radio: 'HiDrive', connectHeading: 'HiDrive Connection', button: 'Connect with HiDrive' },
        { radio: 'Box', connectHeading: 'Box Connection', button: 'Connect with Box' },
      ];

      for (const spec of specs) {
        await act(async () => { selectProviderRadio(container, spec.radio); });
        expect(container.textContent).toContain(spec.connectHeading);
        expect(findButton(container, spec.button)).toBeDefined();
      }

      // Advance to target step using Local source
      await renderForm({ localStorageEnabled: true, oauthProviders: { google: true, onedrive: true, dropbox: true, hidrive: true, box: true } });
      await act(async () => { selectProviderRadio(container, 'Local'); });
      await clickVerifyAndAdvance();

      for (const spec of specs) {
        await act(async () => { selectProviderRadio(container, spec.radio); });
        expect(container.textContent).toContain(spec.connectHeading);
        expect(findButton(container, spec.button)).toBeDefined();
      }
    });
  });

  describe('saved profiles, credential isolation, and save-as-profile', () => {
    it('does not leak ad-hoc credentials when a saved profile is selected and clears stale fields on provider switch', async () => {
      savedProfiles = [
        { id: 'prof-src', name: 'Saved Nextcloud', provider: 'nextcloud' },
        { id: 'prof-dst', name: 'Saved S3', provider: 's3' },
      ];

      await renderForm();

      // Type ad-hoc credentials first, then switch provider -> credentials must reset
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-url')!, 'https://leaked.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'leaked-user');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'leaked-secret');
        selectProviderRadio(container, 'WebDAV');
      });
      expect(container.querySelector<HTMLInputElement>('#source-url')?.value).toBe('');
      expect(container.querySelector<HTMLInputElement>('#source-username')?.value).toBe('');
      expect(container.querySelector<HTMLInputElement>('#source-password')?.value).toBe('');

      // Type credentials, then select a saved profile -> credential inputs vanish and payload sends profile_id with empty credentials
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-url')!, 'https://typed.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'typed-user');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'typed-secret');
        setSelectValue(container.querySelector<HTMLSelectElement>('#connection-profile-source')!, 'prof-src');
      });
      expect(container.querySelector('#source-password')).toBeNull();
      expect(container.querySelector('#saveProfile-source')).toBeNull();
      expect(container.textContent).toContain('Using the saved profile "Saved Nextcloud"');

      // Clearing profile restores manual inputs
      await act(async () => { findButton(container, 'Clear')!.click(); });
      expect(container.querySelector('#source-password')).not.toBeNull();

      // Re-select saved profile and verify step 1 + step 2
      await act(async () => {
        setSelectValue(container.querySelector<HTMLSelectElement>('#connection-profile-source')!, 'prof-src');
      });
      await clickVerifyAndAdvance();

      await act(async () => {
        setSelectValue(container.querySelector<HTMLSelectElement>('#connection-profile-target')!, 'prof-dst');
      });
      await submitConnectForm();

      const testCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/migration/connect/test'))!;
      expect(JSON.parse(String(testCall[1]?.body))).toMatchObject({
        source_profile_id: 'prof-src',
        source_url: '',
        source_username: '',
        source_password: '',
      });

      const connectCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/migration/connect'))!;
      expect(JSON.parse(String(connectCall[1]?.body))).toMatchObject({
        source_profile_id: 'prof-src',
        source_url: '',
        source_username: '',
        source_password: '',
        target_profile_id: 'prof-dst',
        target_url: '',
        target_username: '',
        target_password: '',
      });
    });

    it('defaults blank save-profile names to URL or provider and survives profile-save failure', async () => {
      installDefaultApiMock((url, init) =>
        url.endsWith('/api/profiles') && init?.method === 'POST'
          ? Promise.resolve(new Response(JSON.stringify({ error_code: 'INTERNAL_ERROR' }), { status: 500 }))
          : null
      );

      await renderForm();
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-url')!, 'https://src.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'alice');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'src-pw');
        container.querySelector<HTMLInputElement>('#saveProfile-source')!.click();
      });
      await clickVerifyAndAdvance();

      await act(async () => { selectProviderRadio(container, 'MEGA'); });
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#target-username')!, 'bob@mega.test');
        setInputValue(container.querySelector<HTMLInputElement>('#target-password')!, 'mega-pw');
        container.querySelector<HTMLInputElement>('#saveProfile-target')!.click();
      });
      await submitConnectForm();

      const profilePosts = vi.mocked(apiFetch).mock.calls
        .filter(([url, init]) => String(url).endsWith('/api/profiles') && init?.method === 'POST')
        .map(([, init]) => JSON.parse(String(init?.body)));

      expect(profilePosts).toEqual([
        { name: 'https://src.example.com', provider: 'nextcloud', url: 'https://src.example.com', username: 'alice', password: 'src-pw' },
        { name: 'mega', provider: 'mega', url: '', username: 'bob@mega.test', password: 'mega-pw' },
      ]);
      expect(onConnectSuccess).toHaveBeenCalledTimes(1);
    });
  });

  describe('error handling on test and connect', () => {
    it('stays on step 1 and shows translated error when connection test fails', async () => {
      installDefaultApiMock((url) =>
        url.endsWith('/api/migration/connect/test')
          ? Promise.resolve(new Response(JSON.stringify({ success: false, error_code: 'SOURCE_CONNECTION_FAILED' })))
          : null
      );

      await renderForm();
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-url')!, 'https://src.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'alice');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'wrong');
      });
      await clickVerifyAndAdvance();

      expect(container.querySelector('h1')?.textContent).toBe('Step 1 of 3: Set source');
      expect(container.querySelector('[role="alert"]')?.textContent).toBe(
        'Could not connect to the source. Please check the address and credentials.'
      );
    });

    it('does not invoke onConnectSuccess or save profiles when final connect fails', async () => {
      installDefaultApiMock((url) =>
        url.endsWith('/api/migration/connect')
          ? Promise.resolve(new Response(JSON.stringify({ error_code: 'TARGET_CONNECTION_FAILED' }), { status: 400 }))
          : null
      );

      await renderForm();
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-url')!, 'https://src.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'alice');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'src-pw');
      });
      await clickVerifyAndAdvance();

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#target-url')!, 'https://dst.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#target-username')!, 'bob');
        setInputValue(container.querySelector<HTMLInputElement>('#target-password')!, 'dst-pw');
        container.querySelector<HTMLInputElement>('#saveProfile-target')!.click();
      });
      await submitConnectForm();

      expect(onConnectSuccess).not.toHaveBeenCalled();
      expect(vi.mocked(apiFetch).mock.calls.filter(([url, init]) => String(url).endsWith('/api/profiles') && init?.method === 'POST')).toHaveLength(0);
    });
  });

  describe('OneDrive Outlook calendar/contact opt-in and reconnect', () => {
    it('omits include_outlook by default, offers reconnect when scopes are missing, and hides it once granted', async () => {
      const popup = { closed: false, close: vi.fn() } as unknown as Window;
      const openSpy = vi.spyOn(window, 'open').mockReturnValue(popup);
      installDefaultApiMock();

      await renderForm({ oauthProviders: { onedrive: true } });
      await act(async () => {
        selectProviderRadio(container, 'OneDrive Personal');
      });

      const checkbox = container.querySelector<HTMLInputElement>('#source-outlook-opt-in');
      expect(checkbox).not.toBeNull();
      expect(checkbox!.checked).toBe(false);

      await act(async () => {
        findButton(container, 'Connect with OneDrive')!.click();
      });
      expect(openSpy).toHaveBeenCalledTimes(1);
      const firstAuthUrl = new URL(String(openSpy.mock.calls[0][0]));
      expect(firstAuthUrl.searchParams.get('include_outlook')).toBeNull();

      await act(async () => {
        dispatchOAuthSuccess(popup, 'onedrive', {
          username: 'ada@contoso.test',
          scopes: ['User.Read', 'Files.ReadWrite.All'],
        });
      });

      const reconnectBtn = findButton(container, 'Reconnect with calendars & contacts');
      expect(reconnectBtn).toBeDefined();

      await act(async () => {
        reconnectBtn!.click();
      });
      expect(openSpy).toHaveBeenCalledTimes(2);
      const secondAuthUrl = new URL(String(openSpy.mock.calls[1][0]));
      expect(secondAuthUrl.searchParams.get('include_outlook')).toBe('1');

      await act(async () => {
        dispatchOAuthSuccess(popup, 'onedrive', {
          username: 'ada@contoso.test',
          scopes: ['User.Read', 'Files.ReadWrite.All', 'Calendars.Read', 'Contacts.Read'],
        });
      });

      expect(findButton(container, 'Reconnect with calendars & contacts')).toBeUndefined();
      openSpy.mockRestore();
    });

    it('requests include_outlook=1 when opted in and persists oauth_scopes when saving a profile', async () => {
      const popup = { closed: false, close: vi.fn() } as unknown as Window;
      const openSpy = vi.spyOn(window, 'open').mockReturnValue(popup);
      installDefaultApiMock();

      await renderForm({ oauthProviders: { onedrive: true } });
      await act(async () => {
        selectProviderRadio(container, 'OneDrive Personal');
      });
      await act(async () => {
        container.querySelector<HTMLInputElement>('#source-outlook-opt-in')!.click();
      });
      await act(async () => {
        findButton(container, 'Connect with OneDrive')!.click();
      });
      const authUrl = new URL(String(openSpy.mock.calls[0][0]));
      expect(authUrl.searchParams.get('include_outlook')).toBe('1');

      const granted = ['User.Read', 'Files.ReadWrite.All', 'Calendars.Read', 'Contacts.Read'];
      await act(async () => {
        dispatchOAuthSuccess(popup, 'onedrive', { username: 'ada@contoso.test', scopes: granted });
      });
      expect(findButton(container, 'Reconnect with calendars & contacts')).toBeUndefined();

      await act(async () => {
        container.querySelector<HTMLInputElement>('#saveProfile-source')!.click();
      });
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#profileName-source')!, 'Work M365');
      });
      await clickVerifyAndAdvance();

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#target-url')!, 'https://dst.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#target-username')!, 'bob');
        setInputValue(container.querySelector<HTMLInputElement>('#target-password')!, 'dst-pw');
      });
      await submitConnectForm();

      const postCall = vi.mocked(apiFetch).mock.calls.find(
        ([url, init]) => String(url).endsWith('/api/profiles') && init?.method === 'POST',
      );
      expect(postCall).toBeDefined();
      const body = JSON.parse(String(postCall![1]?.body)) as Record<string, unknown>;
      expect(body.oauth_scopes).toEqual(granted);
      openSpy.mockRestore();
    });

    it('offers reconnect with calendars/contacts for a selected OneDrive profile lacking scopes and hides it when granted', async () => {
      const popup = { closed: false, close: vi.fn() } as unknown as Window;
      const openSpy = vi.spyOn(window, 'open').mockReturnValue(popup);
      let profiles = [
        { id: 'od-files', name: 'OneDrive Files Only', provider: 'onedrive', oauth_scopes: ['User.Read', 'Files.ReadWrite.All'] },
        { id: 'od-full', name: 'OneDrive With Outlook', provider: 'onedrive', oauth_scopes: ['User.Read', 'Files.ReadWrite.All', 'Calendars.Read', 'Contacts.Read'] },
      ];
      installDefaultApiMock((url, init) => {
        if (url.endsWith('/api/profiles') && (!init?.method || init.method === 'GET')) {
          return Promise.resolve(new Response(JSON.stringify({ profiles }), { status: 200 }));
        }
        if (url.endsWith('/api/profiles/od-files') && init?.method === 'PUT') {
          const payload = JSON.parse(String(init.body)) as { oauth_scopes?: string[] };
          profiles = profiles.map((p) => (p.id === 'od-files' ? { ...p, oauth_scopes: payload.oauth_scopes ?? [] } : p));
          return Promise.resolve(new Response(JSON.stringify({ success: true }), { status: 200 }));
        }
        return null;
      });

      await renderForm({ oauthProviders: { onedrive: true } });

      // Profile with Outlook scopes -> no reconnect button.
      await act(async () => {
        setSelectValue(container.querySelector<HTMLSelectElement>('#connection-profile-source')!, 'od-full');
      });
      expect(findButton(container, 'Reconnect with calendars & contacts')).toBeUndefined();

      // Profile without Outlook scopes -> reconnect button shown and updates profile.
      await act(async () => {
        setSelectValue(container.querySelector<HTMLSelectElement>('#connection-profile-source')!, 'od-files');
      });
      const reconnectBtn = findButton(container, 'Reconnect with calendars & contacts');
      expect(reconnectBtn).toBeDefined();

      await act(async () => {
        reconnectBtn!.click();
      });
      const authUrl = new URL(String(openSpy.mock.calls[0][0]));
      expect(authUrl.searchParams.get('include_outlook')).toBe('1');

      await act(async () => {
        dispatchOAuthSuccess(popup, 'onedrive', {
          username: 'ada@contoso.test',
          scopes: ['User.Read', 'Files.ReadWrite.All', 'Calendars.Read', 'Contacts.Read'],
        });
      });
      await flushAsync();

      const putCall = vi.mocked(apiFetch).mock.calls.find(
        ([url, init]) => String(url).endsWith('/api/profiles/od-files') && init?.method === 'PUT',
      );
      expect(putCall).toBeDefined();
      expect(JSON.parse(String(putCall![1]?.body))).toMatchObject({
        oauth_scopes: ['User.Read', 'Files.ReadWrite.All', 'Calendars.Read', 'Contacts.Read'],
      });
      expect(findButton(container, 'Reconnect with calendars & contacts')).toBeUndefined();
      openSpy.mockRestore();
    });
  });

  describe('SharePoint site search and library picker', () => {
    it('selects SharePoint, runs OAuth, searches sites, picks a site and library, and saves a connection pointing at that library', async () => {
      const popup = { closed: false, close: vi.fn() } as unknown as Window;
      const openSpy = vi.spyOn(window, 'open').mockReturnValue(popup);

      installDefaultApiMock((url, init) => {
        if (url.endsWith('/api/sharepoint/sites') && init?.method === 'POST') {
          return Promise.resolve(new Response(JSON.stringify({
            success: true,
            sites: [
              {
                id: 'contoso.sharepoint.com,site-1,web-1',
                display_name: 'Engineering Team',
                name: 'engineering',
                web_url: 'https://contoso.sharepoint.com/sites/engineering',
              },
              {
                id: 'contoso.sharepoint.com,site-2,web-2',
                display_name: 'Marketing Hub',
                name: 'marketing',
                web_url: 'https://contoso.sharepoint.com/sites/marketing',
              },
            ],
          }), { status: 200 }));
        }
        if (url.endsWith('/api/sharepoint/libraries') && init?.method === 'POST') {
          return Promise.resolve(new Response(JSON.stringify({
            success: true,
            libraries: [
              {
                id: 'b!lib-eng-docs',
                name: 'Project Documents',
                web_url: 'https://contoso.sharepoint.com/sites/engineering/Shared%20Documents',
                drive_type: 'documentLibrary',
                connection_url: 'oauth://sharepoint/b!lib-eng-docs',
              },
              {
                id: 'b!lib-eng-specs',
                name: 'Architecture Specs',
                web_url: 'https://contoso.sharepoint.com/sites/engineering/Specs',
                drive_type: 'documentLibrary',
                connection_url: 'oauth://sharepoint/b!lib-eng-specs',
              },
            ],
          }), { status: 200 }));
        }
        return null;
      });

      await renderForm({ oauthProviders: { sharepoint: true } });

      await act(async () => {
        selectProviderRadio(container, 'SharePoint');
      });

      await act(async () => {
        findButton(container, 'Connect with SharePoint')!.click();
      });
      expect(openSpy).toHaveBeenCalledTimes(1);
      const authUrl = new URL(String(openSpy.mock.calls[0][0]));
      expect(authUrl.searchParams.get('provider')).toBe('sharepoint');

      await act(async () => {
        dispatchOAuthSuccess(popup, 'sharepoint', {
          username: 'ada@contoso.test',
          token: 'sp-access-token',
          refreshToken: 'sp-refresh-token',
        });
      });

      // Continuing before selecting a library fails with the translated typed error.
      await clickVerifyAndAdvance();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        'Select a valid SharePoint document library before continuing.',
      );
      expect(vi.mocked(apiFetch).mock.calls.some(([url]) => String(url).endsWith('/api/migration/connect/test'))).toBe(false);

      // Search for a site by name.
      const searchInput = container.querySelector<HTMLInputElement>('#source-sharepoint-site-search');
      expect(searchInput).not.toBeNull();
      await act(async () => {
        setInputValue(searchInput!, 'Engineering');
      });
      await act(async () => {
        findButton(container, 'Search sites')!.click();
        await Promise.resolve();
      });
      await flushAsync();

      const sitesCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/sharepoint/sites'));
      expect(sitesCall).toBeDefined();
      expect(getBearerHeader(sitesCall![1])).toBe('Bearer jwt-token');
      expect(JSON.parse(String(sitesCall![1]?.body))).toEqual({
        access_token: 'sp-access-token',
        query: 'Engineering',
      });

      // Matching sites are displayed; selecting one loads its libraries.
      const siteBtn = findButton(container, 'Engineering Team');
      expect(siteBtn).toBeDefined();
      await act(async () => {
        siteBtn!.click();
        await Promise.resolve();
      });
      await flushAsync();

      const libsCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/sharepoint/libraries'));
      expect(libsCall).toBeDefined();
      expect(JSON.parse(String(libsCall![1]?.body))).toEqual({
        access_token: 'sp-access-token',
        site_id: 'contoso.sharepoint.com,site-1,web-1',
      });

      // Pick a document library.
      const libBtn = findButton(container, 'Project Documents');
      expect(libBtn).toBeDefined();
      await act(async () => {
        libBtn!.click();
      });
      expect(libBtn!.getAttribute('aria-pressed')).toBe('true');

      // Opt in to save profile and verify + connect.
      await act(async () => {
        container.querySelector<HTMLInputElement>('#saveProfile-source')!.click();
      });
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#profileName-source')!, 'Eng Docs');
      });

      await clickVerifyAndAdvance();
      const testCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/migration/connect/test'));
      expect(testCall).toBeDefined();
      expect(JSON.parse(String(testCall![1]?.body))).toMatchObject({
        source_provider: 'sharepoint',
        source_url: 'oauth://sharepoint/b!lib-eng-docs',
        source_username: 'ada@contoso.test',
        source_password: 'sp-access-token',
      });

      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#target-url')!, 'https://dst.example.com');
        setInputValue(container.querySelector<HTMLInputElement>('#target-username')!, 'bob');
        setInputValue(container.querySelector<HTMLInputElement>('#target-password')!, 'dst-pw');
      });
      await submitConnectForm();

      const connectCall = vi.mocked(apiFetch).mock.calls.find(([url]) => String(url).endsWith('/api/migration/connect'));
      expect(connectCall).toBeDefined();
      expect(JSON.parse(String(connectCall![1]?.body))).toMatchObject({
        source_provider: 'sharepoint',
        source_url: 'oauth://sharepoint/b!lib-eng-docs',
      });

      const profileCall = vi.mocked(apiFetch).mock.calls.find(
        ([url, init]) => String(url).endsWith('/api/profiles') && init?.method === 'POST',
      );
      expect(profileCall).toBeDefined();
      expect(JSON.parse(String(profileCall![1]?.body))).toMatchObject({
        name: 'Eng Docs',
        provider: 'sharepoint',
        url: 'oauth://sharepoint/b!lib-eng-docs',
        refresh_token: 'sp-refresh-token',
      });

      openSpy.mockRestore();
    });

    it('handles loading, empty, and translated error states during SharePoint site search and library loading', async () => {
      const popup = { closed: false, close: vi.fn() } as unknown as Window;
      const openSpy = vi.spyOn(window, 'open').mockReturnValue(popup);

      let resolveSearch: ((res: Response) => void) | null = null;
      let searchAttempt = 0;
      let libAttempt = 0;

      installDefaultApiMock((url, init) => {
        if (url.endsWith('/api/sharepoint/sites') && init?.method === 'POST') {
          searchAttempt += 1;
          if (searchAttempt === 1) {
            return new Promise<Response>((resolve) => {
              resolveSearch = resolve;
            });
          }
          if (searchAttempt === 2) {
            return Promise.resolve(new Response(JSON.stringify({ error_code: 'SHAREPOINT_PERMISSION_DENIED' }), { status: 403 }));
          }
          return Promise.resolve(new Response(JSON.stringify({
            success: true,
            sites: [
              {
                id: 'contoso.sharepoint.com,site-1,web-1',
                display_name: 'Empty Site',
                name: 'empty',
                web_url: 'https://contoso.sharepoint.com/sites/empty',
              },
            ],
          }), { status: 200 }));
        }
        if (url.endsWith('/api/sharepoint/libraries') && init?.method === 'POST') {
          libAttempt += 1;
          if (libAttempt === 1) {
            return Promise.resolve(new Response(JSON.stringify({ success: true, libraries: [] }), { status: 200 }));
          }
          return Promise.resolve(new Response(JSON.stringify({ error_code: 'SHAREPOINT_LIBRARIES_FAILED' }), { status: 502 }));
        }
        return null;
      });

      await renderForm({ oauthProviders: { sharepoint: true } });
      await act(async () => {
        selectProviderRadio(container, 'SharePoint');
      });
      await act(async () => {
        findButton(container, 'Connect with SharePoint')!.click();
      });
      await act(async () => {
        dispatchOAuthSuccess(popup, 'sharepoint', { username: 'ada@contoso.test', token: 'sp-tok' });
      });

      // 1. Loading state, then empty sites state.
      const searchInput = container.querySelector<HTMLInputElement>('#source-sharepoint-site-search')!;
      await act(async () => {
        setInputValue(searchInput, 'Nothing');
      });
      await act(async () => {
        findButton(container, 'Search sites')!.click();
      });
      expect(container.textContent).toContain('Searching sites...');

      await act(async () => {
        resolveSearch!(new Response(JSON.stringify({ success: true, sites: [] }), { status: 200 }));
        await Promise.resolve();
      });
      await flushAsync();
      expect(container.textContent).toContain('No SharePoint sites found');

      // 2. Site search error state (translated typed error).
      await act(async () => {
        findButton(container, 'Search sites')!.click();
        await Promise.resolve();
      });
      await flushAsync();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        'Access to SharePoint was denied. Check your site permissions or administrator consent.',
      );

      // 3. Site found, but library list is empty.
      await act(async () => {
        findButton(container, 'Search sites')!.click();
        await Promise.resolve();
      });
      await flushAsync();
      await act(async () => {
        findButton(container, 'Empty Site')!.click();
        await Promise.resolve();
      });
      await flushAsync();
      expect(container.textContent).toContain('No document libraries found for this site.');

      // 4. Library loading error state (translated typed error).
      await act(async () => {
        findButton(container, 'Empty Site')!.click();
        await Promise.resolve();
      });
      await flushAsync();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        'Could not load document libraries for this SharePoint site. Please try again.',
      );

      openSpy.mockRestore();
    });

    it('offers mailboxes and non-Immich file storage targets for a mail source, and hides mailboxes for a file source', async () => {
      savedProfiles = [
        { id: 'p-imap', name: 'Work Mail', provider: 'imap' },
        { id: 'p-nc', name: 'My Nextcloud', provider: 'nextcloud' },
        { id: 'p-immich', name: 'My Immich', provider: 'immich' },
      ];
      await renderForm();

      await act(async () => {
        selectProviderRadio(container, 'IMAP');
      });
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-imap-host')!, 'mail.example.test');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'alice@example.test');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'secret');
      });
      await clickVerifyAndAdvance();

      const targetRadios = Array.from(container.querySelectorAll<HTMLElement>('[role="radio"]'))
        .map((el) => el.textContent?.trim() ?? '');
      expect(targetRadios.some((t) => t.includes('IMAP'))).toBe(true);
      expect(targetRadios.some((t) => t.includes('Nextcloud'))).toBe(true);
      expect(targetRadios.some((t) => t.includes('S3'))).toBe(true);
      expect(targetRadios.some((t) => t.includes('Immich'))).toBe(false);

      const targetProfileOptions = Array.from(container.querySelectorAll<HTMLOptionElement>('select option'))
        .map((o) => o.textContent ?? '');
      expect(targetProfileOptions.some((t) => t.includes('Work Mail'))).toBe(true);
      expect(targetProfileOptions.some((t) => t.includes('My Nextcloud'))).toBe(true);
      expect(targetProfileOptions.some((t) => t.includes('My Immich'))).toBe(false);

      // Going back to a file source must still exclude mail targets.
      await act(async () => {
        findButton(container, 'Back')!.click();
      });
      await act(async () => {
        selectProviderRadio(container, 'Nextcloud');
      });
      await act(async () => {
        setInputValue(container.querySelector<HTMLInputElement>('#source-url')!, 'https://src.example.test');
        setInputValue(container.querySelector<HTMLInputElement>('#source-username')!, 'src-user');
        setInputValue(container.querySelector<HTMLInputElement>('#source-password')!, 'src-pass');
      });
      await clickVerifyAndAdvance();

      const fileTargetRadios = Array.from(container.querySelectorAll<HTMLElement>('[role="radio"]'))
        .map((el) => el.textContent?.trim() ?? '');
      expect(fileTargetRadios.some((t) => t.includes('Nextcloud'))).toBe(true);
      expect(fileTargetRadios.some((t) => t.includes('IMAP'))).toBe(false);
    });

    it('switches from IMAP to Outlook OAuth in one click when M365 is detected and Outlook OAuth is enabled', async () => {
      vi.mocked(apiFetch).mockImplementation((url, init) => {
        if (String(url).endsWith('/api/profiles') && (!init?.method || init.method === 'GET')) {
          return Promise.resolve(new Response(JSON.stringify({ profiles: [] })));
        }
        if (String(url).endsWith('/api/mail/presets')) {
          return Promise.resolve(new Response(JSON.stringify({ presets: [] })));
        }
        if (String(url).endsWith('/api/mail/discover')) {
          return Promise.resolve(new Response(JSON.stringify({
            found: true,
            source: 'mx',
            provider_name: 'Microsoft 365 / Outlook',
            host: 'outlook.office365.com',
            port: 993,
            tls_mode: 'implicit',
            recommended_oauth_provider: 'outlook',
          })));
        }
        throw new Error(`unexpected request ${url}`);
      });

      await renderForm({ oauthProviders: { outlook: true } });

      await act(async () => {
        selectProviderRadio(container, 'IMAP');
      });
      await flushAsync();

      const emailInput = container.querySelector<HTMLInputElement>('#source-username')!;
      await act(async () => {
        setInputValue(emailInput, 'alice@contoso.de');
      });
      await act(async () => {
        emailInput.focus();
        emailInput.blur();
      });
      await flushAsync();

      const switchBtn = findButton(container, 'Switch to Outlook / Microsoft 365');
      expect(switchBtn).toBeDefined();
      await act(async () => {
        switchBtn!.click();
      });
      await flushAsync();

      const outlookRadio = Array.from(container.querySelectorAll<HTMLButtonElement>('[role="radio"]')).find(
        (button) => button.textContent?.includes('Outlook'),
      );
      expect(outlookRadio?.getAttribute('aria-checked')).toBe('true');
    });
  });
});
