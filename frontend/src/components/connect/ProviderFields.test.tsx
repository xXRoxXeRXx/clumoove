import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../../i18n';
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
