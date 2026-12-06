import { beforeEach, describe, expect, it, vi } from 'vitest';
import { adminApi } from './admin';
import { apiJson } from '../utils/apiClient';

vi.mock('../utils/apiClient', () => ({ apiJson: vi.fn() }));

describe('adminApi', () => {
  beforeEach(() => {
    vi.mocked(apiJson).mockReset();
  });

  it('forwards normalized network failures from apiJson', async () => {
    const failure = { ok: false as const, status: 0, networkError: true };
    vi.mocked(apiJson).mockResolvedValueOnce(failure);

    await expect(adminApi.listUsers({})).resolves.toEqual(failure);
    expect(apiJson).toHaveBeenCalledWith('/api/admin/users', { method: 'GET' });
  });

  it('encodes user IDs before placing them in a path segment', async () => {
    vi.mocked(apiJson).mockResolvedValueOnce({ ok: true, status: 204, data: {} });

    await adminApi.suspendUser('user/id?x=1');

    expect(apiJson).toHaveBeenCalledWith(
      '/api/admin/users/user%2Fid%3Fx%3D1/suspend',
      { method: 'POST' },
    );
  });

  it('sends JSON content type and serialized body on mutations', async () => {
    vi.mocked(apiJson).mockResolvedValueOnce({ ok: true, status: 200, data: {} });

    await adminApi.updateRole('user-1', 'ADMIN');

    expect(apiJson).toHaveBeenCalledWith('/api/admin/users/user-1/role', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ role: 'ADMIN' }),
    });
  });
});
