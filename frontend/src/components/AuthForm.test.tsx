import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import { apiJson } from '../utils/apiClient';
import { AuthForm } from './AuthForm';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

vi.mock('../utils/apiClient', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../utils/apiClient')>();
  return { ...actual, apiJson: vi.fn() };
});

function setInputValue(input: HTMLInputElement, value: string): void {
  const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set;
  setter?.call(input, value);
  input.dispatchEvent(new Event('input', { bubbles: true }));
}

describe('AuthForm TOTP completion', () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    vi.mocked(apiJson).mockReset();
    vi.mocked(apiJson).mockImplementation((url) => {
      const path = String(url);
      if (path.endsWith('/api/auth/login')) {
        return Promise.resolve({ ok: true, status: 200, data: { totp_required: true, temp_session: 'twofa-session' } });
      }
      if (path.endsWith('/api/auth/totp')) {
        return Promise.resolve({ ok: true, status: 202, data: { must_change_password: true, temp_session: 'must-change-session' } });
      }
      return Promise.resolve({ ok: true, status: 200, data: {} });
    });
  });

  afterEach(() => {
    act(() => root?.unmount());
    container?.remove();
  });

  it('moves a completed TOTP login into password rotation when required', async () => {
    const onAuthSuccess = vi.fn();
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);

    await act(async () => {
      root.render(<AuthForm onAuthSuccess={onAuthSuccess} />);
      await Promise.resolve();
    });

    await act(async () => {
      setInputValue(container.querySelector<HTMLInputElement>('#auth-email')!, 'user@example.test');
      setInputValue(container.querySelector<HTMLInputElement>('#auth-password')!, 'correct-password');
      container.querySelector('form')!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await Promise.resolve();
    });

    await act(async () => {
      expect(container.querySelector('#totp-code')?.getAttribute('autocomplete')).toBe('one-time-code');
      setInputValue(container.querySelector<HTMLInputElement>('#totp-code')!, '123456');
      container.querySelector('form')!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await Promise.resolve();
    });

    expect(onAuthSuccess).not.toHaveBeenCalled();
    expect(container.querySelector('#must-change-new-password')).not.toBeNull();
    expect(vi.mocked(apiJson)).toHaveBeenCalledWith(
      '/api/auth/totp',
      expect.objectContaining({ body: JSON.stringify({ temp_session: 'twofa-session', code: '123456' }) }),
    );
  });

  it('asks for a backup code when the server can no longer check the authenticator app', async () => {
    vi.mocked(apiJson).mockImplementation((url) => Promise.resolve(
      String(url).endsWith('/api/auth/login')
        ? { ok: true, status: 200, data: { totp_required: true, temp_session: 'twofa-session' } }
        : String(url).endsWith('/api/auth/totp')
          ? { ok: false, status: 401, networkError: false, errorCode: 'TOTP_SECRET_UNREADABLE' }
          : { ok: true, status: 200, data: {} },
    ));
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<AuthForm onAuthSuccess={vi.fn()} />);
      await Promise.resolve();
    });
    await act(async () => {
      setInputValue(container.querySelector<HTMLInputElement>('#auth-email')!, 'user@example.test');
      setInputValue(container.querySelector<HTMLInputElement>('#auth-password')!, 'correct-password');
      container.querySelector('form')!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await Promise.resolve();
    });
    await act(async () => {
      setInputValue(container.querySelector<HTMLInputElement>('#totp-code')!, '123456');
      container.querySelector('form')!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      await Promise.resolve();
    });

    expect(container.querySelector('[role="alert"]')?.textContent).toContain(i18n.t('errors.TOTP_SECRET_UNREADABLE'));
    expect(container.querySelector('label[for="totp-code"]')?.textContent).toBe(i18n.t('auth.backupCode'));
    const input = container.querySelector<HTMLInputElement>('#totp-code')!;
    // Backup codes contain letters, which a numeric keyboard cannot type.
    expect(input.inputMode || input.getAttribute('inputmode')).toBe('text');
    expect(input.value).toBe('');
  });
});
