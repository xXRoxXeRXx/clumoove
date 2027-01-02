import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../../i18n';
import { resetMailPresetsCache } from '../../api/mailDiscovery';
import { configureApiClient } from '../../utils/apiClient';
import { createConnectionDraft, type ConnectionDraft } from './connectionWorkflow';
import { ProviderFields } from './ProviderFields';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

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

describe('ProviderFields', () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
  });

  async function renderFields(
    draftOverrides: Partial<ConnectionDraft> = {},
    props: Partial<{
      idPrefix: string;
      editing: boolean;
      gmailOAuthEnabled: boolean;
      onChange: (patch: Partial<ConnectionDraft>) => void;
      onOpenOAuthPopup: () => void;
      onToggleHelp: () => void;
    }> = {},
  ) {
    const onChange = props.onChange ?? vi.fn();
    const onOpenOAuthPopup = props.onOpenOAuthPopup ?? vi.fn();
    const draft: ConnectionDraft = { ...createConnectionDraft(), ...draftOverrides };
    await act(async () => {
      root.render(
        <ProviderFields
          draft={draft}
          onChange={onChange}
          idPrefix={props.idPrefix ?? 'test'}
          editing={props.editing}
          gmailOAuthEnabled={props.gmailOAuthEnabled}
          onOpenOAuthPopup={onOpenOAuthPopup}
          onToggleHelp={props.onToggleHelp}
        />,
      );
    });
    return { onChange, onOpenOAuthPopup };
  }

  it('derives accessible input IDs from idPrefix and emits partial ConnectionDraft patches', async () => {
    const { onChange } = await renderFields({ provider: 'nextcloud' }, { idPrefix: 'source' });

    const urlInput = container.querySelector<HTMLInputElement>('#source-url');
    const userInput = container.querySelector<HTMLInputElement>('#source-username');
    const passInput = container.querySelector<HTMLInputElement>('#source-password');
    expect(urlInput).not.toBeNull();
    expect(userInput).not.toBeNull();
    expect(passInput).not.toBeNull();

    await act(async () => {
      setInputValue(urlInput!, 'https://cloud.example.com');
      setInputValue(userInput!, 'alice');
      setInputValue(passInput!, 'secret');
    });

    expect(onChange).toHaveBeenCalledWith({ url: 'https://cloud.example.com' });
    expect(onChange).toHaveBeenCalledWith({ username: 'alice' });
    expect(onChange).toHaveBeenCalledWith({ password: 'secret' });
  });

  it('renders optional help guide toggle for WebDAV/Nextcloud providers only when onToggleHelp is provided', async () => {
    await renderFields({ provider: 'nextcloud' });
    expect(container.textContent).not.toContain('Help guide');

    const onToggleHelp = vi.fn();
    await renderFields({ provider: 'nextcloud' }, { onToggleHelp });
    const helpBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) =>
      b.textContent?.includes('Help guide'),
    );
    expect(helpBtn).toBeDefined();
    await act(async () => { helpBtn!.click(); });
    expect(onToggleHelp).toHaveBeenCalledTimes(1);
  });

  it('patches nested SMB, S3, SFTP, and FTPS sub-objects atomically', async () => {
    const { onChange: onSmbChange } = await renderFields({ provider: 'smb' }, { idPrefix: 'src' });
    await act(async () => {
      setInputValue(container.querySelector<HTMLInputElement>('#src-smb-host')!, '10.0.0.1');
    });
    expect(onSmbChange).toHaveBeenCalledWith({
      smb: { host: '10.0.0.1', port: '445', share: '', domain: '' },
    });

    const { onChange: onFtpChange } = await renderFields({ provider: 'ftp' }, { idPrefix: 'dst' });
    await act(async () => {
      setSelectValue(container.querySelector<HTMLSelectElement>('#dst-ftp-tls-mode')!, 'implicit');
    });
    expect(onFtpChange).toHaveBeenCalledWith({
      ftp: { host: '', port: '990', tlsMode: 'implicit' },
    });
  });

  it('handles OAuth connect heading, popup trigger, and disconnect patch', async () => {
    const onOpenOAuthPopup = vi.fn();
    await renderFields({ provider: 'google' }, { onOpenOAuthPopup });
    expect(container.textContent).toContain('Google Connection');
    const connectBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) =>
      b.textContent?.includes('Connect with Google'),
    );
    expect(connectBtn).toBeDefined();
    await act(async () => { connectBtn!.click(); });
    expect(onOpenOAuthPopup).toHaveBeenCalledTimes(1);

    const { onChange } = await renderFields({
      provider: 'google',
      oauthUser: 'alice@gmail.com',
      password: 'tok',
      refreshToken: 'ref',
      tokenExpiresIn: 3600,
    });
    expect(container.textContent).toContain('Connected as alice@gmail.com');
    const disconnectBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) =>
      b.textContent?.includes('Disconnect'),
    );
    await act(async () => { disconnectBtn!.click(); });
    expect(onChange).toHaveBeenCalledWith({
      password: '',
      refreshToken: '',
      tokenExpiresIn: 0,
      oauthUser: '',
      oauthScopes: [],
    });
  });

  it('shows Outlook calendar/contact opt-in only for OneDrive and toggles includeOutlook', async () => {
    await renderFields({ provider: 'google' });
    expect(container.querySelector('input[type="checkbox"]')).toBeNull();

    const { onChange } = await renderFields({ provider: 'onedrive' }, { idPrefix: 'source' });
    const checkbox = container.querySelector<HTMLInputElement>('#source-outlook-opt-in');
    expect(checkbox).not.toBeNull();
    expect(checkbox!.checked).toBe(false);
    expect(container.textContent).toContain('Include Outlook calendars and contacts (read-only)');

    await act(async () => {
      checkbox!.click();
    });
    expect(onChange).toHaveBeenCalledWith({ includeOutlook: true });
  });

  it('shows reconnect with calendars/contacts for connected OneDrive lacking scopes and hides it when granted', async () => {
    const onOpenOAuthPopup = vi.fn();
    await renderFields(
      {
        provider: 'onedrive',
        oauthUser: 'ada@contoso.test',
        password: 'tok',
        refreshToken: 'ref',
        oauthScopes: ['User.Read', 'Files.ReadWrite.All'],
      },
      { onOpenOAuthPopup },
    );

    const reconnectBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) =>
      b.textContent?.includes('Reconnect with calendars & contacts'),
    );
    expect(reconnectBtn).toBeDefined();
    await act(async () => {
      reconnectBtn!.click();
    });
    expect(onOpenOAuthPopup).toHaveBeenCalledWith({ includeOutlook: true });

    await renderFields(
      {
        provider: 'onedrive',
        oauthUser: 'ada@contoso.test',
        password: 'tok',
        refreshToken: 'ref',
        oauthScopes: ['User.Read', 'Files.ReadWrite.All', 'Calendars.Read', 'Contacts.Read'],
      },
      { onOpenOAuthPopup },
    );
    const reconnectBtnAfter = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) =>
      b.textContent?.includes('Reconnect with calendars & contacts'),
    );
    expect(reconnectBtnAfter).toBeUndefined();
  });

  it('renders Gmail app-password fields directly without OAuth when Google OAuth is not configured', async () => {
    await renderFields(
      { provider: 'gmail', gmailAuthMode: 'app_password' },
      { gmailOAuthEnabled: false },
    );

    expect(container.querySelector('[role="radiogroup"]')).toBeNull();
    expect(container.querySelector('#test-username')).not.toBeNull();
    expect(container.querySelector('#test-password')).not.toBeNull();
    expect(container.textContent).toContain('imap.gmail.com');
  });

  it('lets Gmail switch between Google OAuth and app password when Google OAuth is configured', async () => {
    const onChange = vi.fn();
    await renderFields(
      { provider: 'gmail', gmailAuthMode: 'oauth' },
      { gmailOAuthEnabled: true, onChange },
    );

    const radios = Array.from(container.querySelectorAll<HTMLButtonElement>('[role="radio"]'));
    expect(radios).toHaveLength(2);
    expect(radios[0].getAttribute('aria-checked')).toBe('true');
    expect(container.querySelector('#test-username')).toBeNull();

    await act(async () => {
      radios[1].click();
    });
    expect(onChange).toHaveBeenCalledWith(expect.objectContaining({
      gmailAuthMode: 'app_password',
      url: 'imaps://imap.gmail.com:993',
    }));
  });
});

describe('ProviderFields IMAP presets and autodiscover', () => {
  let container: HTMLDivElement;
  let root: Root;
  const fetchMock = vi.fn();

  const samplePresets = [
    { id: 'gmx', name: 'GMX', host: 'imap.gmx.net', port: 993, tls_mode: 'implicit', hint_key: 'gmx_webde_imap_enable' },
    { id: 't-online', name: 'T-Online', host: 'secureimap.t-online.de', port: 993, tls_mode: 'implicit', hint_key: 't_online_email_password' },
    { id: 'icloud', name: 'iCloud Mail', host: 'imap.mail.me.com', port: 993, tls_mode: 'implicit', hint_key: 'app_password_required' },
  ];

  async function flushAsync() {
    for (let i = 0; i < 4; i++) {
      await act(async () => {
        await Promise.resolve();
      });
    }
  }

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    resetMailPresetsCache();
    fetchMock.mockReset();
    vi.stubGlobal('fetch', fetchMock);
    configureApiClient({
      apiUrl: 'https://api.example.test',
      getAccessToken: () => 'jwt-token',
      setAccessToken: vi.fn(),
      onAuthFailure: vi.fn(),
    });
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
    vi.unstubAllGlobals();
  });

  async function renderImap(
    draftOverrides: Partial<ConnectionDraft> = {},
    props: Partial<{
      editing: boolean;
      oauthProviders: Record<string, boolean>;
      onChange: (patch: Partial<ConnectionDraft>) => void;
      onSwitchProvider: (provider: 'gmail' | 'outlook') => void;
    }> = {},
  ) {
    const onChange = props.onChange ?? vi.fn();
    const draft: ConnectionDraft = { ...createConnectionDraft(), provider: 'imap', ...draftOverrides };
    await act(async () => {
      root.render(
        <ProviderFields
          draft={draft}
          onChange={onChange}
          idPrefix="imap-test"
          editing={props.editing}
          oauthProviders={props.oauthProviders}
          onSwitchProvider={props.onSwitchProvider}
          onOpenOAuthPopup={vi.fn()}
        />,
      );
    });
    await flushAsync();
    return { onChange, draft };
  }

  it('orders email and preset selector above password and server settings, and applies selected preset with localized hint', async () => {
    fetchMock.mockResolvedValueOnce(new Response(JSON.stringify({ presets: samplePresets })));
    const { onChange } = await renderImap();

    const inputs = Array.from(container.querySelectorAll<HTMLElement>('#imap-test-username, #imap-test-imap-preset, #imap-test-password, #imap-test-imap-host, #imap-test-imap-port, #imap-test-imap-tls-mode'));
    expect(inputs.map((el) => el.id)).toEqual([
      'imap-test-username',
      'imap-test-imap-preset',
      'imap-test-password',
      'imap-test-imap-host',
      'imap-test-imap-port',
      'imap-test-imap-tls-mode',
    ]);

    const presetSelect = container.querySelector<HTMLSelectElement>('#imap-test-imap-preset')!;
    await act(async () => {
      setSelectValue(presetSelect, 'gmx');
    });

    expect(onChange).toHaveBeenCalledWith({
      imap: { host: 'imap.gmx.net', port: '993', tlsMode: 'implicit' },
    });
    expect(container.textContent).toContain('Detected settings for GMX');
    expect(container.textContent).toContain('IMAP/POP3 access is enabled');
  });

  it('extracts only the domain on email blur (never sending the local part) and fills detected settings', async () => {
    fetchMock.mockImplementation((url) => {
      if (String(url).endsWith('/api/mail/presets')) {
        return Promise.resolve(new Response(JSON.stringify({ presets: samplePresets })));
      }
      if (String(url).endsWith('/api/mail/discover')) {
        return Promise.resolve(new Response(JSON.stringify({
          found: true,
          source: 'mx',
          provider_name: 'ALL-INKL',
          host: 'w0123456.kasserver.com',
          port: 993,
          tls_mode: 'implicit',
          hint_key: 'all_inkl_username',
        })));
      }
      throw new Error(`unexpected ${url}`);
    });

    const onChange = vi.fn();
    await renderImap({ username: 'secret.local.part@acme.de' }, { onChange });

    const emailInput = container.querySelector<HTMLInputElement>('#imap-test-username')!;
    await act(async () => {
      emailInput.focus();
      emailInput.blur();
    });
    await flushAsync();

    const discoverCall = fetchMock.mock.calls.find(([url]) => String(url).endsWith('/api/mail/discover'));
    expect(discoverCall).toBeDefined();
    expect(discoverCall![1]?.body).toBe(JSON.stringify({ domain: 'acme.de' }));
    expect(String(discoverCall![1]?.body)).not.toContain('secret.local.part');

    expect(onChange).toHaveBeenCalledWith({
      imap: { host: 'w0123456.kasserver.com', port: '993', tlsMode: 'implicit' },
    });
    expect(container.textContent).toContain('Detected settings for ALL-INKL');
    expect(container.textContent).toContain('mailbox ID');
  });

  it('protects manual server edits from automatic blur discovery, but allows explicit Detect button', async () => {
    fetchMock.mockImplementation((url) => {
      if (String(url).endsWith('/api/mail/presets')) {
        return Promise.resolve(new Response(JSON.stringify({ presets: samplePresets })));
      }
      if (String(url).endsWith('/api/mail/discover')) {
        return Promise.resolve(new Response(JSON.stringify({
          found: true,
          source: 'autoconfig',
          host: 'imap.autoconfig.test',
          port: 993,
          tls_mode: 'implicit',
        })));
      }
      throw new Error(`unexpected ${url}`);
    });

    const onChange = vi.fn();
    await renderImap({ username: 'alice@autoconfig.test' }, { onChange });

    // Manually edit host -> sets manual override
    const hostInput = container.querySelector<HTMLInputElement>('#imap-test-imap-host')!;
    await act(async () => {
      setInputValue(hostInput, 'custom.host.test');
    });
    onChange.mockClear();

    // Blur should NOT trigger discovery
    const emailInput = container.querySelector<HTMLInputElement>('#imap-test-username')!;
    await act(async () => {
      emailInput.focus();
      emailInput.blur();
    });
    await flushAsync();
    expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/api/mail/discover'))).toBe(false);

    // Clicking explicit Detect settings button SHOULD trigger discovery and apply result
    const detectBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) =>
      b.textContent?.includes('Detect settings'),
    )!;
    await act(async () => {
      detectBtn.click();
    });
    await flushAsync();

    expect(onChange).toHaveBeenCalledWith({
      imap: { host: 'imap.autoconfig.test', port: '993', tlsMode: 'implicit' },
    });
    expect(container.textContent).toContain('HTTPS Autoconfig');
  });

  it('never auto-discovers on load or blur in editing mode unless user explicitly clicks Detect', async () => {
    fetchMock.mockImplementation((url) => {
      if (String(url).endsWith('/api/mail/presets')) {
        return Promise.resolve(new Response(JSON.stringify({ presets: samplePresets })));
      }
      if (String(url).endsWith('/api/mail/discover')) {
        return Promise.resolve(new Response(JSON.stringify({
          found: true,
          source: 'srv',
          host: 'new.srv.test',
          port: 993,
          tls_mode: 'implicit',
        })));
      }
      throw new Error(`unexpected ${url}`);
    });

    const onChange = vi.fn();
    await renderImap(
      { username: 'alice@srv.test', imap: { host: 'saved.host.test', port: '993', tlsMode: 'implicit' } },
      { editing: true, onChange },
    );

    const emailInput = container.querySelector<HTMLInputElement>('#imap-test-username')!;
    await act(async () => {
      emailInput.focus();
      emailInput.blur();
    });
    await flushAsync();

    expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/api/mail/discover'))).toBe(false);
    expect(onChange).not.toHaveBeenCalled();

    const detectBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) =>
      b.textContent?.includes('Detect settings'),
    )!;
    await act(async () => {
      detectBtn.click();
    });
    await flushAsync();

    expect(onChange).toHaveBeenCalledWith({
      imap: { host: 'new.srv.test', port: '993', tlsMode: 'implicit' },
    });
  });

  it('shows OAuth switch banner only when recommended provider is enabled and triggers onSwitchProvider', async () => {
    fetchMock.mockImplementation((url) => {
      if (String(url).endsWith('/api/mail/presets')) {
        return Promise.resolve(new Response(JSON.stringify({ presets: samplePresets })));
      }
      if (String(url).endsWith('/api/mail/discover')) {
        return Promise.resolve(new Response(JSON.stringify({
          found: true,
          source: 'mx',
          provider_name: 'Google Workspace / Gmail',
          host: 'imap.gmail.com',
          port: 993,
          tls_mode: 'implicit',
          recommended_oauth_provider: 'gmail',
        })));
      }
      throw new Error(`unexpected ${url}`);
    });

    // Disabled OAuth -> banner hidden
    const onSwitchDisabled = vi.fn();
    await renderImap({ username: 'alice@gsuite.test' }, { oauthProviders: { gmail: false }, onSwitchProvider: onSwitchDisabled });
    await act(async () => {
      const input = container.querySelector<HTMLInputElement>('#imap-test-username')!;
      input.focus();
      input.blur();
    });
    await flushAsync();
    expect(container.textContent).not.toContain('Switch to Gmail');

    // Enabled OAuth -> banner shown and clickable
    const onSwitchEnabled = vi.fn();
    await renderImap({ username: 'alice@gsuite2.test' }, { oauthProviders: { gmail: true }, onSwitchProvider: onSwitchEnabled });
    const detectBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) =>
      b.textContent?.includes('Detect settings'),
    )!;
    await act(async () => {
      detectBtn.click();
    });
    await flushAsync();

    const switchBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) =>
      b.textContent?.includes('Switch to Gmail'),
    );
    expect(switchBtn).toBeDefined();
    await act(async () => {
      switchBtn!.click();
    });
    expect(onSwitchEnabled).toHaveBeenCalledWith('gmail');
  });

  it('shows a calm neutral notice without an error alert when discovery misses or fails', async () => {
    fetchMock.mockImplementation((url) => {
      if (String(url).endsWith('/api/mail/presets')) {
        return Promise.resolve(new Response(JSON.stringify({ presets: samplePresets })));
      }
      if (String(url).endsWith('/api/mail/discover')) {
        return Promise.resolve(new Response(JSON.stringify({ found: false })));
      }
      throw new Error(`unexpected ${url}`);
    });

    await renderImap({ username: 'alice@unknown.test' });
    await act(async () => {
      const input = container.querySelector<HTMLInputElement>('#imap-test-username')!;
      input.focus();
      input.blur();
    });
    await flushAsync();

    expect(container.textContent).toContain('No IMAP settings were detected automatically');
    expect(container.querySelector('[role="alert"]')).toBeNull();
  });

  it('preserves an explicitly selected preset and hint when the user subsequently enters an email and blurs', async () => {
    fetchMock.mockImplementation((url) => {
      if (String(url).endsWith('/api/mail/presets')) {
        return Promise.resolve(new Response(JSON.stringify({ presets: samplePresets })));
      }
      if (String(url).endsWith('/api/mail/discover')) {
        return Promise.resolve(new Response(JSON.stringify({ found: false })));
      }
      throw new Error(`unexpected ${url}`);
    });

    const onChange = vi.fn();
    await renderImap({ username: 'alice@custom-domain.test' }, { onChange });

    const presetSelect = container.querySelector<HTMLSelectElement>('#imap-test-imap-preset')!;
    await act(async () => {
      setSelectValue(presetSelect, 't-online');
    });
    expect(container.textContent).toContain('Detected settings for T-Online');
    expect(container.textContent).toContain('separate email password');

    onChange.mockClear();
    const emailInput = container.querySelector<HTMLInputElement>('#imap-test-username')!;
    await act(async () => {
      emailInput.focus();
      emailInput.blur();
    });
    await flushAsync();

    // Auto-discovery must NOT have fired or clobbered the chosen preset/hint
    expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/api/mail/discover'))).toBe(false);
    expect(onChange).not.toHaveBeenCalled();
    expect(container.textContent).toContain('Detected settings for T-Online');
    expect(container.textContent).toContain('separate email password');
  });
});
