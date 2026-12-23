import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import { AdminPanel } from './AdminPanel';
import { adminApi } from '../api/admin';
import { getInstanceSettings, updateInstanceSetting } from '../api/settings';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

const mockConfirm = vi.fn();

vi.mock('../contexts/useConfirm', () => ({
  useConfirm: () => mockConfirm,
}));

vi.mock('../api/admin', () => ({
  adminApi: {
    listUsers: vi.fn(),
    createUser: vi.fn(),
    suspendUser: vi.fn(),
    reactivateUser: vi.fn(),
    updateRole: vi.fn(),
    deleteUser: vi.fn(),
    listMigrations: vi.fn(),
    listSyncs: vi.fn(),
    stats: vi.fn(),
    auditLog: vi.fn(),
    getOAuth: vi.fn(),
    updateOAuth: vi.fn(),
    deleteOAuth: vi.fn(),
    getSMTP: vi.fn(),
    updateSMTP: vi.fn(),
    testSMTP: vi.fn(),
    deleteSMTP: vi.fn(),
  },
}));

vi.mock('../api/settings', () => ({
  getInstanceSettings: vi.fn(),
  updateInstanceSetting: vi.fn(),
}));

const flush = async () => {
  for (let i = 0; i < 4; i++) {
    await act(async () => {
      await new Promise((r) => setTimeout(r, 15));
    });
  }
};

function setInputValue(input: HTMLInputElement | HTMLSelectElement, value: string): void {
  const proto = input instanceof HTMLSelectElement ? HTMLSelectElement.prototype : HTMLInputElement.prototype;
  Object.getOwnPropertyDescriptor(proto, 'value')?.set?.call(input, value);
  input.dispatchEvent(new Event('input', { bubbles: true }));
  input.dispatchEvent(new Event('change', { bubbles: true }));
}

describe('AdminPanel', () => {
  let container: HTMLDivElement;
  let root: Root;
  const onBack = vi.fn();

  const adminUser = { id: 'admin-1', role: 'ADMIN' };

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    onBack.mockReset();
    mockConfirm.mockReset();
    mockConfirm.mockResolvedValue(true);

    vi.mocked(adminApi.listUsers).mockResolvedValue({
      ok: true,
      status: 200,
      data: {
        users: [
          {
            id: 'admin-1',
            email: 'admin@example.com',
            display_name: 'Admin One',
            role: 'ADMIN',
            active: true,
            created_at: '2026-01-01T10:00:00Z',
          },
          {
            id: 'user-2',
            email: 'bob@example.com',
            display_name: 'Bob',
            role: 'USER',
            active: true,
            created_at: '2026-01-02T10:00:00Z',
          },
        ],
        total: 2,
      },
    });
    vi.mocked(adminApi.createUser).mockResolvedValue({ ok: true, status: 201, data: { id: 'user-3' } });
    vi.mocked(adminApi.suspendUser).mockResolvedValue({ ok: true, status: 200, data: undefined });
    vi.mocked(adminApi.reactivateUser).mockResolvedValue({ ok: true, status: 200, data: undefined });
    vi.mocked(adminApi.updateRole).mockResolvedValue({ ok: true, status: 200, data: undefined });
    vi.mocked(adminApi.deleteUser).mockResolvedValue({ ok: true, status: 204, data: undefined });

    vi.mocked(adminApi.listMigrations).mockResolvedValue({
      ok: true,
      status: 200,
      data: {
        migrations: [
          {
            id: 'mig-1',
            user_id: 'user-2',
            owner_email: 'bob@example.com',
            status: 'COMPLETED',
            source_provider: 'nextcloud',
            source_url: 'https://source.example.test',
            target_provider: 's3',
            target_url: 'https://target.example.test',
            processed_files: 5,
            total_files: 5,
            processed_bytes: 1024,
            total_bytes: 1024,
            created_at: '2026-02-01T10:00:00Z',
          },
        ],
        total: 1,
      },
    });
    vi.mocked(adminApi.listSyncs).mockResolvedValue({
      ok: true,
      status: 200,
      data: {
        syncs: [
          {
            id: 'sync-1',
            user_id: 'user-1',
            owner_email: 'alice@example.com',
            status: 'RUNNING',
            direction: 'one_way',
            interval_minutes: 60,
            source_provider: 'google',
            target_provider: 'dropbox',
            processed_files: 3,
            total_files: 10,
            processed_bytes: 2048,
            total_bytes: 4096,
            created_at: '2026-02-02T10:00:00Z',
          },
        ],
        total: 1,
      },
    });
    vi.mocked(adminApi.stats).mockResolvedValue({
      ok: true,
      status: 200,
      data: {
        total_users: 12,
        active_users: 10,
        migrations_by_status: { COMPLETED: 7 },
        syncs_by_status: { RUNNING: 2 },
        tasks_by_status: { DONE: 40 },
      },
    });
    vi.mocked(adminApi.auditLog).mockResolvedValue({
      ok: true,
      status: 200,
      data: {
        entries: [
          {
            id: 1,
            action: 'LOGIN_SUCCESS',
            user_id: 'admin-123456',
            target: 'session',
            details: '',
            ip: '127.0.0.1',
            created_at: '2026-02-03T12:00:00Z',
          },
        ],
        total: 1,
      },
    });
    vi.mocked(adminApi.getOAuth).mockResolvedValue({
      ok: true,
      status: 200,
      data: {
        redirect_uri: 'https://app.example.test/api/oauth/callback',
        providers: [
          {
            provider: 'google',
            client_id: 'google-client-id',
            client_secret_set: true,
            configured: true,
          },
        ],
      },
    });
    vi.mocked(adminApi.updateOAuth).mockResolvedValue({ ok: true, status: 200, data: undefined });
    vi.mocked(adminApi.getSMTP).mockResolvedValue({
      ok: true,
      status: 200,
      data: {
        configured: true,
        smtp_host: 'smtp.example.test',
        smtp_port: 587,
        smtp_username: 'mailer',
        smtp_password_set: true,
        smtp_from_email: 'noreply@example.test',
        smtp_from_name: 'Clumoove',
        smtp_encryption: 'starttls',
      },
    });
    vi.mocked(adminApi.testSMTP).mockResolvedValue({ ok: true, status: 200, data: undefined });
    vi.mocked(getInstanceSettings).mockResolvedValue({
      ok: true,
      status: 200,
      data: { registrations_enabled: 'false' },
    });
    vi.mocked(updateInstanceSetting).mockResolvedValue({ ok: true, status: 200, data: undefined });

    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root?.unmount());
    container?.remove();
    vi.clearAllMocks();
  });

  async function renderAdmin(user: { id?: string; role?: string } | null = adminUser) {
    await act(async () => {
      root.render(<AdminPanel user={user} onBack={onBack} />);
      await Promise.resolve();
    });
    await flush();
  }

  it('renders nothing for non-admin users', async () => {
    await renderAdmin({ id: 'user-1', role: 'USER' });
    expect(container.innerHTML).toBe('');
  });

  it('lists users, supports user creation, suspend, role toggle, and delete', async () => {
    await renderAdmin();

    expect(container.textContent).toContain('admin@example.com');
    expect(container.textContent).toContain('bob@example.com');

    // Delete button is shown for bob but not for current admin user
    const deleteButtons = container.querySelectorAll<HTMLButtonElement>(`button[aria-label="${i18n.t('admin.users.delete')}"]`);
    expect(deleteButtons).toHaveLength(1);

    // Suspend bob
    const suspendButtons = container.querySelectorAll<HTMLButtonElement>(`button[aria-label="${i18n.t('admin.users.suspend')}"]`);
    await act(async () => {
      suspendButtons[1].click();
    });
    await flush();
    expect(adminApi.suspendUser).toHaveBeenCalledWith('user-2');

    // Toggle bob's role
    const roleButtons = container.querySelectorAll<HTMLButtonElement>(`button[aria-label="${i18n.t('admin.users.toggleRole')}"]`);
    await act(async () => {
      roleButtons[1].click();
    });
    await flush();
    expect(adminApi.updateRole).toHaveBeenCalledWith('user-2', 'ADMIN');

    // Delete bob
    await act(async () => {
      deleteButtons[0].click();
    });
    await flush();
    expect(adminApi.deleteUser).toHaveBeenCalledWith('user-2');

    // Create a new user
    const createToggle = Array.from(container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes(i18n.t('admin.users.create')),
    )!;
    await act(async () => {
      createToggle.click();
    });

    const emailInput = container.querySelector<HTMLInputElement>('input[name="email"]')!;
    const nameInput = container.querySelector<HTMLInputElement>('input[name="display_name"]')!;
    const passwordInput = container.querySelector<HTMLInputElement>('input[name="password"]')!;
    await act(async () => {
      setInputValue(emailInput, 'carol@example.com');
      setInputValue(nameInput, 'Carol');
      setInputValue(passwordInput, 'very-secure-password-123');
    });
    await act(async () => {
      emailInput.form?.requestSubmit();
    });
    await flush();

    expect(adminApi.createUser).toHaveBeenCalledWith({
      email: 'carol@example.com',
      display_name: 'Carol',
      password: 'very-secure-password-123',
      role: 'USER',
      must_change_password: true,
    });
  });

  it('switches to migrations, stats, and audit tabs and renders fetched data', async () => {
    await renderAdmin();

    // Migrations tab
    await act(async () => {
      container.querySelector<HTMLButtonElement>('#admin-tab-migrations')!.click();
    });
    await flush();
    expect(container.textContent).toContain('bob@example.com');
    expect(container.textContent).toContain('alice@example.com');

    // Stats tab
    await act(async () => {
      container.querySelector<HTMLButtonElement>('#admin-tab-stats')!.click();
    });
    await flush();
    expect(container.textContent).toContain('12');
    expect(container.textContent).toContain('40');

    // Audit tab
    await act(async () => {
      container.querySelector<HTMLButtonElement>('#admin-tab-audit')!.click();
    });
    await flush();
    expect(container.textContent).toContain('127.0.0.1');

    const actionSelect = container.querySelector<HTMLSelectElement>(`select[aria-label="${i18n.t('admin.audit.allActions')}"]`)!;
    await act(async () => {
      setInputValue(actionSelect, 'LOGIN_SUCCESS');
    });
    await flush();
    expect(adminApi.auditLog).toHaveBeenLastCalledWith(expect.objectContaining({ action: 'LOGIN_SUCCESS' }));
  });

  it('toggles registrations, updates OAuth provider, and tests SMTP on the system tab', async () => {
    await renderAdmin();

    await act(async () => {
      container.querySelector<HTMLButtonElement>('#admin-tab-system')!.click();
    });
    await flush();

    // Toggle registrations
    const regSwitch = container.querySelector<HTMLElement>('[role="switch"]')!;
    await act(async () => {
      regSwitch.click();
    });
    await flush();
    expect(updateInstanceSetting).toHaveBeenCalledWith({ key: 'registrations_enabled', value: 'true' });

    // OAuth redirect URI rendered and provider update submitted
    expect(container.querySelector<HTMLInputElement>(`input[aria-label="${i18n.t('admin.system.oauth.redirectTitle')}"]`)?.value)
      .toBe('https://app.example.test/api/oauth/callback');

    const oauthClientIdInput = Array.from(container.querySelectorAll<HTMLInputElement>('input')).find(
      (input) => input.value === 'google-client-id',
    )!;
    await act(async () => {
      setInputValue(oauthClientIdInput, 'google-client-id-updated');
    });
    await act(async () => {
      expect(oauthClientIdInput.form?.querySelector('input[type="password"]')?.getAttribute('autocomplete')).toBe('new-password');
      oauthClientIdInput.form?.requestSubmit();
    });
    await flush();
    expect(adminApi.updateOAuth).toHaveBeenCalledWith('google', { client_id: 'google-client-id-updated' });

    // Test SMTP button
    const smtpTestBtn = Array.from(container.querySelectorAll('button')).find((b) =>
      b.textContent?.includes(i18n.t('admin.system.smtp.test')),
    )!;
    await act(async () => {
      smtpTestBtn.click();
    });
    await flush();
    expect(adminApi.testSMTP).toHaveBeenCalledTimes(1);
  });
});
