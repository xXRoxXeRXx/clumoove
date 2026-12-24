import { configureApiClient } from '../utils/apiClient';
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import { SettingsPage } from './SettingsPage';
import {
  changePassword,
  deleteAvatar,
  disableTwoFactor,
  enableTwoFactor,
  getEmailChangeAvailability,
  getTwoFactorStatus,
  requestEmailChange,
  setupTwoFactor,
  updateCurrentUserProfile,
  uploadAvatar,
} from '../api/auth';
import {
  getNotificationSettings,
  testNotificationSetting,
  updateNotificationSetting,
} from '../api/settings';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

const mockSetPreference = vi.fn();
const mockConfirm = vi.fn();

vi.mock('../contexts/useThemeContext', () => ({
  useThemeContext: () => ({
    preference: 'auto' as const,
    setPreference: mockSetPreference,
    systemTheme: 'light' as const,
  }),
}));

vi.mock('../contexts/useConfirm', () => ({
  useConfirm: () => mockConfirm,
}));

vi.mock('./ConnectionManager', () => ({
  ConnectionManager: () => <div data-testid="connection-manager">Connections</div>,
}));

vi.mock('../api/auth', () => ({
  changePassword: vi.fn(),
  deleteAvatar: vi.fn(),
  disableTwoFactor: vi.fn(),
  enableTwoFactor: vi.fn(),
  getEmailChangeAvailability: vi.fn(),
  getTwoFactorStatus: vi.fn(),
  requestEmailChange: vi.fn(),
  setupTwoFactor: vi.fn(),
  updateCurrentUserProfile: vi.fn(),
  uploadAvatar: vi.fn(),
}));

vi.mock('../api/settings', () => ({
  getNotificationSettings: vi.fn(),
  testNotificationSetting: vi.fn(),
  updateNotificationSetting: vi.fn(),
}));

const flush = async () => {
  for (let i = 0; i < 4; i++) {
    await act(async () => {
      await new Promise((r) => setTimeout(r, 10));
    });
  }
};

function setInputValue(input: HTMLInputElement, value: string): void {
  const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set;
  setter?.call(input, value);
  input.dispatchEvent(new Event('input', { bubbles: true }));
  input.dispatchEvent(new Event('change', { bubbles: true }));
}

describe('SettingsPage', () => {
  let container: HTMLDivElement;
  let root: Root;
  const onBack = vi.fn();
  const onUpdateUser = vi.fn();

  const defaultUser = {
    id: 'user-1',
    email: 'alice@example.com',
    display_name: 'Alice',
    role: 'USER',
  };

  beforeEach(async () => {
    vi.stubGlobal('__APP_VERSION__', '0.19.0');
    await i18n.changeLanguage('en');
    onBack.mockReset();
    onUpdateUser.mockReset();
    mockSetPreference.mockReset();
    mockConfirm.mockReset();
    mockConfirm.mockResolvedValue(true);

    vi.mocked(getTwoFactorStatus).mockResolvedValue({ ok: true, status: 200, data: { totp_enabled: false } });
    vi.mocked(getEmailChangeAvailability).mockResolvedValue({ ok: true, status: 200, data: { available: true } });
    vi.mocked(getNotificationSettings).mockResolvedValue({
      ok: true,
      status: 200,
      data: {
        email_available: true,
        channels: [
          { type: 'email', enabled: true },
          { type: 'gotify', enabled: false, config: { url: 'https://gotify.example.test' } },
        ],
      },
    });
    vi.mocked(updateCurrentUserProfile).mockReset();
    vi.mocked(changePassword).mockReset();
    vi.mocked(requestEmailChange).mockReset();
    vi.mocked(setupTwoFactor).mockReset();
    vi.mocked(enableTwoFactor).mockReset();
    vi.mocked(disableTwoFactor).mockReset();
    vi.mocked(deleteAvatar).mockReset();
    vi.mocked(uploadAvatar).mockReset();
    vi.mocked(updateNotificationSetting).mockReset();
    vi.mocked(testNotificationSetting).mockReset();

    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root?.unmount());
    container?.remove();
    vi.unstubAllGlobals();
    vi.clearAllMocks();
  });

  async function renderSettings(props: Partial<React.ComponentProps<typeof SettingsPage>> = {}) {
    await act(async () => {
      root.render(
        <SettingsPage
          apiUrl="https://api.example.test"
          user={defaultUser}
          onBack={onBack}
          onUpdateUser={onUpdateUser}
          {...props}
        />,
      );
      await Promise.resolve();
    });
    await flush();
  }

  it('navigates between tabs via click and keyboard and triggers onBack', async () => {
    await renderSettings();

    const accountTab = container.querySelector<HTMLButtonElement>('#settings-tab-account')!;
    const connectionsTab = container.querySelector<HTMLButtonElement>('#settings-tab-connections')!;
    const tablist = container.querySelector<HTMLElement>('[role="tablist"]')!;

    expect(accountTab.getAttribute('aria-selected')).toBe('true');

    await act(async () => {
      tablist.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }));
    });
    expect(connectionsTab.getAttribute('aria-selected')).toBe('true');
    expect(container.querySelector('[data-testid="connection-manager"]')).not.toBeNull();

    await act(async () => {
      tablist.dispatchEvent(new KeyboardEvent('keydown', { key: 'End', bubbles: true }));
    });
    expect(container.querySelector('#settings-tab-about')?.getAttribute('aria-selected')).toBe('true');

    const backBtn = Array.from(container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes(i18n.t('settings.back')),
    );
    await act(async () => {
      backBtn?.click();
    });
    expect(onBack).toHaveBeenCalledTimes(1);
  });

  it('updates display name and calls onUpdateUser', async () => {
    vi.mocked(updateCurrentUserProfile).mockResolvedValueOnce({
      ok: true,
      status: 200,
      data: { display_name: 'Alice Updated' },
    });
    await renderSettings();

    const nameInput = container.querySelector<HTMLInputElement>(`input[placeholder="${i18n.t('auth.namePlaceholder')}"]`)!;
    await act(async () => {
      setInputValue(nameInput, 'Alice Updated');
    });

    const saveBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button[type="submit"]')).find((b) =>
      b.textContent?.includes(i18n.t('settings.saveChanges')),
    )!;
    expect(saveBtn.disabled).toBe(false);

    await act(async () => {
      saveBtn.form?.requestSubmit();
    });
    await flush();

    expect(updateCurrentUserProfile).toHaveBeenCalledWith({ displayName: 'Alice Updated' });
    expect(onUpdateUser).toHaveBeenCalledWith({ ...defaultUser, display_name: 'Alice Updated' });
    expect(container.textContent).toContain(i18n.t('settings.messages.profileUpdated'));
  });

  it('validates password rules and submits password change', async () => {
    vi.mocked(changePassword).mockResolvedValueOnce({ ok: true, status: 200, data: { access_token: 'reissued-token' } });
    const setAccessToken = vi.fn();
    configureApiClient({ apiUrl: '', getAccessToken: () => 'old', setAccessToken, onAuthFailure: vi.fn() });
    await renderSettings();

    const currentInput = container.querySelector<HTMLInputElement>('input[name="current_password"]')!;
    const newInput = container.querySelector<HTMLInputElement>('input[name="new_password"]')!;
    const confirmInput = container.querySelector<HTMLInputElement>('input[name="confirm_password"]')!;

    // Mismatch
    await act(async () => {
      setInputValue(currentInput, 'old-password-123');
      setInputValue(newInput, 'new-strong-password-1');
      setInputValue(confirmInput, 'different-password-1');
    });
    await act(async () => {
      currentInput.form?.requestSubmit();
    });
    expect(changePassword).not.toHaveBeenCalled();
    expect(container.textContent).toContain(i18n.t('settings.messages.passwordMismatch'));

    // Too short
    await act(async () => {
      setInputValue(newInput, 'short');
      setInputValue(confirmInput, 'short');
    });
    await act(async () => {
      currentInput.form?.requestSubmit();
    });
    expect(changePassword).not.toHaveBeenCalled();
    expect(container.textContent).toContain(i18n.t('settings.messages.passwordTooShort'));

    // Valid
    await act(async () => {
      setInputValue(newInput, 'new-strong-password-123');
      setInputValue(confirmInput, 'new-strong-password-123');
    });
    await act(async () => {
      currentInput.form?.requestSubmit();
    });
    await flush();

    expect(changePassword).toHaveBeenCalledWith({
      currentPassword: 'old-password-123',
      newPassword: 'new-strong-password-123',
      confirmPassword: 'new-strong-password-123',
    });
    expect(setAccessToken).toHaveBeenCalledWith('reissued-token');
    expect(container.textContent).toContain(i18n.t('settings.messages.passwordChanged'));
  });

  it('requests email change when available', async () => {
    vi.mocked(requestEmailChange).mockResolvedValueOnce({ ok: true, status: 200, data: undefined });
    await renderSettings();

    const emailInput = container.querySelector<HTMLInputElement>('input[type="email"]')!;
    await act(async () => {
      setInputValue(emailInput, 'new@example.com');
    });
    await act(async () => {
      emailInput.form?.requestSubmit();
    });
    await flush();

    expect(requestEmailChange).toHaveBeenCalledWith({ newEmail: 'new@example.com' });
    expect(container.textContent).toContain(i18n.t('settings.messages.emailSent'));
  });

  it('completes 2FA setup, enable, and disable workflows', async () => {
    vi.mocked(setupTwoFactor).mockResolvedValueOnce({
      ok: true,
      status: 200,
      data: {
        otpauth_uri: 'otpauth://totp/clumoove',
        qr_png: 'data:image/png;base64,AAAA',
        secret: 'SECRET123',
      },
    });
    vi.mocked(enableTwoFactor).mockResolvedValueOnce({
      ok: true,
      status: 200,
      data: { backup_codes: ['CODE-1111', 'CODE-2222'] },
    });
    vi.mocked(disableTwoFactor).mockResolvedValueOnce({ ok: true, status: 200, data: undefined });

    await renderSettings();

    const setupBtn = Array.from(container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes(i18n.t('settings.setup')),
    )!;
    await act(async () => {
      setupBtn.click();
    });
    await flush();

    expect(container.textContent).toContain('SECRET123');
    const codeInput = container.querySelector<HTMLInputElement>('input[placeholder="123456"]')!;
    await act(async () => {
      setInputValue(codeInput, '654321');
    });
    await act(async () => {
      codeInput.form?.requestSubmit();
    });
    await flush();

    expect(enableTwoFactor).toHaveBeenCalledWith({ code: '654321' });
    expect(container.textContent).toContain('CODE-1111');
    expect(container.textContent).toContain('CODE-2222');

    // Re-render with totp_enabled: true to exercise disable
    vi.mocked(getTwoFactorStatus).mockResolvedValueOnce({ ok: true, status: 200, data: { totp_enabled: true } });
    await act(async () => {
      root.unmount();
      root = createRoot(container);
    });
    await renderSettings();

    const disableInput = container.querySelector<HTMLInputElement>('input[name="disable_code"]')!;
    await act(async () => {
      setInputValue(disableInput, '111222');
    });
    await act(async () => {
      disableInput.form?.requestSubmit();
    });
    await flush();

    expect(disableTwoFactor).toHaveBeenCalledWith({ code: '111222' });
    expect(container.textContent).toContain(i18n.t('settings.messages.totpDisabled'));
  });

  it('accepts a backup code and clears the notice when the authenticator app no longer works', async () => {
    vi.mocked(getTwoFactorStatus).mockResolvedValue({ ok: true, status: 200, data: { totp_enabled: true } });
    vi.mocked(disableTwoFactor).mockResolvedValueOnce({ ok: true, status: 200, data: undefined });
    const user = { ...defaultUser, totp_enabled: true, totp_setup_required: true };
    await renderSettings({ user });

    const input = container.querySelector<HTMLInputElement>('input[name="disable_code"]')!;
    expect(input.getAttribute('inputmode')).toBe('text');
    await act(async () => { setInputValue(input, 'ABCDE23456'); });
    await act(async () => { input.form?.requestSubmit(); });
    await flush();

    expect(disableTwoFactor).toHaveBeenCalledWith({ code: 'ABCDE23456' });
    expect(onUpdateUser).toHaveBeenCalledWith({ ...user, totp_enabled: false, totp_setup_required: false });
  });

  it('switches appearance theme preference', async () => {
    await renderSettings({ initialTab: 'appearance' });

    const darkBtn = Array.from(container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes(i18n.t('settings.dark')),
    )!;
    await act(async () => {
      darkBtn.click();
    });

    expect(mockSetPreference).toHaveBeenCalledWith('dark');
  });

  it('toggles email notifications and tests push channel notifications', async () => {
    vi.mocked(updateNotificationSetting).mockResolvedValue({ ok: true, status: 200, data: undefined });
    vi.mocked(testNotificationSetting).mockResolvedValue({ ok: true, status: 200, data: undefined });

    await renderSettings({ initialTab: 'notifications' });

    const emailSwitch = container.querySelector<HTMLElement>('[role="switch"]')!;
    await act(async () => {
      emailSwitch.click();
    });
    await flush();

    expect(updateNotificationSetting).toHaveBeenCalledWith({ type: 'email', enabled: false });

    const testButtons = Array.from(container.querySelectorAll('button')).filter((b) =>
      b.textContent?.includes(i18n.t('settings.notificationTest')),
    );
    await act(async () => {
      testButtons[0].click();
    });
    await flush();

    expect(testNotificationSetting).toHaveBeenCalledWith({
      type: 'gotify',
      enabled: false,
      config: { url: 'https://gotify.example.test', token: '' },
    });
    expect(container.textContent).toContain(i18n.t('settings.notificationTestSent'));
  });
});
