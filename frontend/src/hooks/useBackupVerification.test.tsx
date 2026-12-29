import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import { apiJson } from '../utils/apiClient';
import { useBackupVerification } from './useBackupVerification';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

vi.mock('../utils/apiClient', async () => ({
  ...await vi.importActual<typeof import('../utils/apiClient')>('../utils/apiClient'),
  apiJson: vi.fn(),
}));

const ok = (data: unknown) => ({ ok: true as const, status: 200, data });
const verify = (state: string) => ({
  id: 'v1', state, verify_mode: 'METADATA', byte_budget: null, processed_bytes: 0,
  total_packs: 10, checked_packs: 5, missing_packs: 0, damaged_packs: 0,
});

describe('useBackupVerification', () => {
  let root: Root;
  let latest: ReturnType<typeof useBackupVerification>;
  let list: unknown[];
  let onError: ReturnType<typeof vi.fn<(message: string) => void>>;

  function Probe() {
    latest = useBackupVerification({ jobID: 'job-1', onError });
    return null;
  }
  const mount = async () => { await act(async () => { root.render(<Probe />); }); };
  const advance = async (ms: number) => { await act(async () => { await vi.advanceTimersByTimeAsync(ms); }); };
  const listCalls = () => vi.mocked(apiJson).mock.calls.filter(([url, options]) => url === '/api/backup/job-1/verify' && !options).length;
  const startBodies = () => vi.mocked(apiJson).mock.calls
    .filter(([url, options]) => url === '/api/backup/job-1/verify' && options?.method === 'POST')
    .map(([, options]) => JSON.parse(String(options!.body)));

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    vi.useFakeTimers();
    vi.clearAllMocks();
    list = [];
    onError = vi.fn<(message: string) => void>();
    vi.mocked(apiJson).mockImplementation(async (_url, options) => ok(options?.method === 'POST' ? null : list));
    root = createRoot(document.createElement('div'));
  });

  afterEach(() => {
    act(() => root.unmount());
    vi.useRealTimers();
  });

  it('updates while a check is active and stops when it ends', async () => {
    list = [verify('RUNNING')];
    await mount();
    expect(listCalls()).toBe(1);

    list = [verify('COMPLETED')];
    await advance(3000);
    expect(latest.verifies[0].state).toBe('COMPLETED');
    expect(listCalls()).toBe(2);

    await advance(30_000);
    expect(listCalls()).toBe(2);
  });

  it('stops updating on unmount', async () => {
    list = [verify('RUNNING')];
    await mount();
    act(() => root.unmount());
    await advance(30_000);
    expect(listCalls()).toBe(1);
  });

  it('starts a budgeted check and begins updating', async () => {
    await mount();
    await act(async () => { latest.setMode('BUDGETED'); latest.setBudgetMiB(128); });
    list = [verify('PENDING')];
    await act(async () => { await latest.start(); });

    expect(startBodies()).toEqual([{ mode: 'BUDGETED', byte_budget: 128 * 1024 * 1024 }]);
    expect(latest.verifies[0].state).toBe('PENDING');
    const calls = listCalls();
    await advance(3000);
    expect(listCalls()).toBe(calls + 1);
  });

  it('needs a confirmation for a full check', async () => {
    await mount();
    await act(async () => { latest.setMode('FULL'); });
    expect(latest.canStart).toBe(false);
    await act(async () => { await latest.start(); });
    expect(startBodies()).toEqual([]);

    await act(async () => { latest.setFullConfirmed(true); });
    await act(async () => { await latest.start(); });
    expect(startBodies()).toEqual([{ mode: 'FULL', confirm_full: true }]);
  });

  it('cancels a check and reports a refusal', async () => {
    list = [verify('RUNNING')];
    await mount();
    vi.mocked(apiJson).mockResolvedValueOnce({ ok: false, networkError: false, status: 429, errorCode: 'RATE_LIMITED' });
    await act(async () => { await latest.cancel('v1'); });
    expect(apiJson).toHaveBeenLastCalledWith('/api/backup/job-1/verify/v1/cancel', { method: 'POST' });
    expect(onError).toHaveBeenLastCalledWith(expect.stringContaining('Too many requests'));
    expect(latest.busy).toBe(false);
  });
});
