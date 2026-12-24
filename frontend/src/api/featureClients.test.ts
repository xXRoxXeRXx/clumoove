import { beforeEach, describe, expect, it, vi } from 'vitest';
import { apiFetch, apiJson } from '../utils/apiClient';
import { connectMigration, testMigrationConnection, updateMigrationBandwidth } from './migrations';
import { listConnectionProfiles } from './profiles';
import { startSync } from './sync';
import {
  cancelBackupVerify,
  cancelRestorePreview,
  cancelRestoreRun,
  consumeRestorePreview,
  replaceBackupCredentials,
  createRestorePreview,
  downloadRestoreReport,
  getBackup,
  getRestorePreview,
  getRestoreRun,
  listBackupSnapshots,
  listBackupVerifies,
  listRestoreRunItems,
  listRestoreRuns,
  listSnapshotItems,
  startBackupVerify,
  updateBackup,
} from './backups';
import {
  changePassword,
  confirmEmailChange,
  deleteAvatar,
  disableTwoFactor,
  enableTwoFactor,
  getEmailChangeAvailability,
  getTwoFactorStatus,
  requestEmailChange,
  requestPasswordReset,
  setupTwoFactor,
  submitTotp,
  updateCurrentUserProfile,
  uploadAvatar,
} from './auth';
import { getInstanceSettings, getPublicSettings, updateInstanceSetting, updateNotificationSetting } from './settings';
import { listErrors } from './errors';

vi.mock('../utils/apiClient', () => ({
  apiFetch: vi.fn(),
  apiJson: vi.fn(),
  trackCookieRequest: (run: (signal: AbortSignal) => unknown) => run(new AbortController().signal),
}));

describe('feature API clients', () => {
  beforeEach(() => {
    vi.mocked(apiFetch).mockReset();
    vi.mocked(apiJson).mockReset();
  });

  it('sends typed migration updates to their feature endpoint', async () => {
    await updateMigrationBandwidth({ migrationId: 'migration 1', limitMbps: 25 });

    expect(apiJson).toHaveBeenCalledWith(
      '/api/migration/migration%201/bandwidth',
      expect.objectContaining({ method: 'PUT', body: JSON.stringify({ limit_mbps: 25 }) }),
    );
  });

  it('sends sync actions through the sync client', async () => {
    await startSync({ syncId: 'sync 1' });

    expect(apiJson).toHaveBeenCalledWith(
      '/api/sync/sync%201/start',
      expect.objectContaining({ method: 'POST' }),
    );
  });

  it('preserves normalized backup failures for the view layer', async () => {
    const failure = { ok: false as const, status: 403, errorCode: 'FORBIDDEN', networkError: false };
    vi.mocked(apiJson).mockResolvedValueOnce(failure);

    await expect(getBackup({ backupId: 'backup-1' })).resolves.toEqual(failure);
  });

  it('uses the existing TOTP session contract and cookie credentials', async () => {
    await submitTotp({ tempSession: 'session', code: '123456' });

    expect(apiJson).toHaveBeenCalledWith('/api/auth/totp', expect.objectContaining({
      method: 'POST', credentials: 'include', body: JSON.stringify({ temp_session: 'session', code: '123456' }),
    }));
  });

  it('keeps auth and notification payloads within their feature clients', async () => {
    await requestPasswordReset({ email: 'user@example.test' });
    await updateNotificationSetting({ type: 'email', enabled: true });

    expect(apiJson).toHaveBeenNthCalledWith(1, '/api/auth/forgot-password', expect.objectContaining({ method: 'POST', body: JSON.stringify({ email: 'user@example.test' }) }));
    expect(apiJson).toHaveBeenNthCalledWith(2, '/api/settings/notifications', expect.objectContaining({ method: 'PUT', body: JSON.stringify({ type: 'email', enabled: true }) }));
  });

  it('reads and updates instance and public settings through the settings client', async () => {
    await getPublicSettings();
    await getInstanceSettings();
    await updateInstanceSetting({ key: 'registrations_enabled', value: 'true' });

    expect(apiJson).toHaveBeenNthCalledWith(1, '/api/settings');
    expect(apiJson).toHaveBeenNthCalledWith(2, '/api/settings');
    expect(apiJson).toHaveBeenNthCalledWith(3, '/api/settings', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ key: 'registrations_enabled', value: 'true' }),
    });
  });

  it('fetches paginated errors through the errors client', async () => {
    await listErrors({ endpoint: '/api/sync/sync-1/errors', limit: 20, offset: 40 });

    expect(apiJson).toHaveBeenCalledWith('/api/sync/sync-1/errors?limit=20&offset=40');
  });

  it('routes 2FA, profile, avatar, password, and email-change calls through the auth client', async () => {
    await getTwoFactorStatus();
    await setupTwoFactor();
    await enableTwoFactor({ code: '123456' });
    await disableTwoFactor({ code: '654321' });
    await getEmailChangeAvailability();
    await updateCurrentUserProfile({ displayName: 'Alice' });
    await uploadAvatar({ avatar: 'data:image/png;base64,abc' });
    await deleteAvatar();
    await changePassword({ currentPassword: 'old', newPassword: 'new-password-123', confirmPassword: 'new-password-123' });
    await requestEmailChange({ newEmail: 'new@example.test' });
    await confirmEmailChange({ token: 'email-token' });

    expect(apiJson).toHaveBeenNthCalledWith(1, '/api/auth/2fa/status');
    expect(apiJson).toHaveBeenNthCalledWith(2, '/api/auth/2fa/setup', { method: 'GET' });
    expect(apiJson).toHaveBeenNthCalledWith(3, '/api/auth/2fa/enable', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ code: '123456' }),
    });
    expect(apiJson).toHaveBeenNthCalledWith(4, '/api/auth/2fa/disable', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ code: '654321' }),
    });
    expect(apiJson).toHaveBeenNthCalledWith(5, '/api/auth/email-change-available');
    expect(apiJson).toHaveBeenNthCalledWith(6, '/api/auth/me', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ display_name: 'Alice' }),
    });
    expect(apiJson).toHaveBeenNthCalledWith(7, '/api/user/avatar', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ avatar: 'data:image/png;base64,abc' }),
    });
    expect(apiJson).toHaveBeenNthCalledWith(8, '/api/user/avatar', { method: 'DELETE' });
    expect(apiJson).toHaveBeenNthCalledWith(9, '/api/auth/change-password', {
      method: 'POST',
      signal: expect.any(AbortSignal),
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ current_password: 'old', new_password: 'new-password-123', confirm_password: 'new-password-123' }),
    });
    expect(apiJson).toHaveBeenNthCalledWith(10, '/api/auth/change-email', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ new_email: 'new@example.test' }),
    });
    expect(apiJson).toHaveBeenNthCalledWith(11, '/api/auth/confirm-email-change', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ token: 'email-token' }),
    });
  });

  it('routes backup update, snapshot, verify, and restore calls through the backups client', async () => {
    const job = { backupId: 'job 1' };

    await updateBackup({ ...job, payload: { cron_expression: '0 * * * *', timezone: 'UTC', retention_count: 5, threads: 2 } });
    await listBackupSnapshots(job);
    await listSnapshotItems({ ...job, snapshotId: 'snap 1', path: '/docs' });
    await listBackupVerifies(job);
    await startBackupVerify({ ...job, payload: { mode: 'full' } });
    await cancelBackupVerify({ ...job, verifyId: 'ver 1' });
    const previewPayload = {
      selected_paths: ['/docs'],
      target_root: '/restore',
      conflict_strategy: 'RENAME',
      threads: 4,
      bandwidth_mbps: 0,
    };
    await createRestorePreview({ ...job, snapshotId: 'snap 1', payload: previewPayload });
    await listRestoreRuns();
    await getRestorePreview({ previewId: 'prev 1' });
    await consumeRestorePreview({ previewId: 'prev 1' });
    await cancelRestorePreview({ previewId: 'prev 1' });
    await getRestoreRun({ runId: 'run 1' });
    await listRestoreRunItems({ runId: 'run 1' });
    await cancelRestoreRun({ runId: 'run 1' });
    await downloadRestoreReport({ runId: 'run 1' });

    expect(apiJson).toHaveBeenNthCalledWith(1, '/api/backup/job%201', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ cron_expression: '0 * * * *', timezone: 'UTC', retention_count: 5, threads: 2 }),
    });
    expect(apiJson).toHaveBeenNthCalledWith(2, '/api/backup/job%201/snapshots');
    expect(apiJson).toHaveBeenNthCalledWith(3, '/api/backup/job%201/snapshots/snap%201/items?path=%2Fdocs');
    expect(apiJson).toHaveBeenNthCalledWith(4, '/api/backup/job%201/verify');
    expect(apiJson).toHaveBeenNthCalledWith(5, '/api/backup/job%201/verify', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ mode: 'full' }),
    });
    expect(apiJson).toHaveBeenNthCalledWith(6, '/api/backup/job%201/verify/ver%201/cancel', { method: 'POST' });
    expect(apiJson).toHaveBeenNthCalledWith(7, '/api/backup/job%201/snapshots/snap%201/restore/previews', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(previewPayload),
    });
    expect(apiJson).toHaveBeenNthCalledWith(8, '/api/restore');
    expect(apiJson).toHaveBeenNthCalledWith(9, '/api/restore/previews/prev%201');
    expect(apiJson).toHaveBeenNthCalledWith(10, '/api/restore/previews/prev%201/consume', { method: 'POST' });
    expect(apiJson).toHaveBeenNthCalledWith(11, '/api/restore/previews/prev%201/cancel', { method: 'POST' });
    expect(apiJson).toHaveBeenNthCalledWith(12, '/api/restore/runs/run%201');
    expect(apiJson).toHaveBeenNthCalledWith(13, '/api/restore/runs/run%201/items');
    expect(apiJson).toHaveBeenNthCalledWith(14, '/api/restore/runs/run%201/cancel', { method: 'POST' });
    expect(apiFetch).toHaveBeenCalledWith('/api/restore/runs/run%201/report');

    await consumeRestorePreview({ previewId: 'prev 1', passphrase: 'correct horse battery staple' });
    expect(apiJson).toHaveBeenLastCalledWith('/api/restore/previews/prev%201/consume', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: '{"passphrase":"correct horse battery staple"}',
    });

    await replaceBackupCredentials({ backupId: 'job 1', role: 'target', profileId: 'p-1' });
    expect(apiJson).toHaveBeenLastCalledWith('/api/backup/job%201/credentials', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: '{"role":"target","profile_id":"p-1"}',
    });
  });

  it('routes migration connect helpers and profile list through apiJson', async () => {
    await testMigrationConnection({ payload: { role: 'source' } });
    await connectMigration({ payload: { source_provider: 'nextcloud' } });
    await listConnectionProfiles();

    expect(apiJson).toHaveBeenNthCalledWith(1, '/api/migration/connect/test', expect.objectContaining({
      method: 'POST',
      body: JSON.stringify({ role: 'source' }),
    }));
    expect(apiJson).toHaveBeenNthCalledWith(2, '/api/migration/connect', expect.objectContaining({
      method: 'POST',
      body: JSON.stringify({ source_provider: 'nextcloud' }),
    }));
    expect(apiJson).toHaveBeenNthCalledWith(3, '/api/profiles', undefined);
  });
});
