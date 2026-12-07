import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import type { ApiJsonResult } from '../utils/apiClient';
import { connectSseLoop, type SseHandlers } from '../utils/sse';
import {
  decodeJobListDetailFrame,
  useLiveTransferDetail,
  type LiveTransferDetail,
  type LiveTransferDetailAdapter,
} from './useLiveTransferDetail';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

vi.mock('../utils/sse', () => ({ connectSseLoop: vi.fn(() => new Promise<void>(() => {})) }));

type Deferred<T> = {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (reason?: unknown) => void;
};

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

interface TestJob {
  id: string;
  status: string;
  label: string;
}

function okResult<T>(data: T): ApiJsonResult<T> {
  return { ok: true, status: 200, data };
}

describe('useLiveTransferDetail', () => {
  let container: HTMLDivElement;
  let root: Root;
  let latest: LiveTransferDetail<TestJob>;
  let sseHandlers: SseHandlers | undefined;
  let sseSignal: AbortSignal | undefined;
  let onRetryScheduled: ((delayMs: number) => void) | undefined;

  function DetailProbe({
    id,
    adapter,
    onItem,
    onReset,
  }: {
    id: string;
    adapter: LiveTransferDetailAdapter<TestJob>;
    onItem?: (item: TestJob) => void;
    onReset?: () => void;
  }) {
    latest = useLiveTransferDetail({ id, adapter, onItem, onReset });
    return (
      <output>
        {JSON.stringify({
          item: latest.item,
          loading: latest.loading,
          error: latest.error,
          serverUnreachable: latest.serverUnreachable,
        })}
      </output>
    );
  }

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    sseHandlers = undefined;
    sseSignal = undefined;
    onRetryScheduled = undefined;
    vi.mocked(connectSseLoop).mockReset();
    vi.mocked(connectSseLoop).mockImplementation((options) => {
      sseHandlers = options.handlers;
      sseSignal = options.signal;
      onRetryScheduled = options.onRetryScheduled;
      return new Promise<void>(() => {});
    });
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
    vi.restoreAllMocks();
  });

  it('suppresses a stale snapshot and aborts its request when a stream frame arrives first', async () => {
    const snapshot = deferred<ApiJsonResult<TestJob>>();
    let snapshotSignal: AbortSignal | undefined;
    const onItem = vi.fn();
    const adapter: LiveTransferDetailAdapter<TestJob> = {
      fetchSnapshot: (_id, signal) => {
        snapshotSignal = signal;
        return snapshot.promise;
      },
      streamUrl: (id) => `/api/job/${id}/stream`,
      eventName: 'job',
      decodeFrame: (data) => ({ kind: 'update', item: JSON.parse(data) as TestJob }),
      loadFailureKey: 'sync.loadFailed',
    };

    await act(async () => {
      root.render(<DetailProbe id="job-1" adapter={adapter} onItem={onItem} />);
    });
    expect(latest.loading).toBe(true);

    await act(async () => {
      sseHandlers?.onEvent('job', JSON.stringify({ id: 'job-1', status: 'RUNNING', label: 'live' }));
      snapshot.resolve(okResult({ id: 'job-1', status: 'PENDING', label: 'stale' }));
      await Promise.resolve();
    });

    expect(latest.loading).toBe(false);
    expect(latest.item).toEqual({ id: 'job-1', status: 'RUNNING', label: 'live' });
    expect(snapshotSignal?.aborted).toBe(true);
    expect(onItem).toHaveBeenCalledTimes(1);
    expect(onItem).toHaveBeenCalledWith({ id: 'job-1', status: 'RUNNING', label: 'live' });
  });

  it('normalizes the initial snapshot and applies subsequent stream updates', async () => {
    const onItem = vi.fn();
    const adapter: LiveTransferDetailAdapter<TestJob> = {
      fetchSnapshot: () => Promise.resolve(okResult({ id: 'job-1', status: 'PENDING', label: 'raw' })),
      normalizeSnapshot: (item) => ({ ...item, label: `normalized:${item.label}` }),
      streamUrl: (id) => `/api/job/${id}/stream`,
      eventName: 'job',
      decodeFrame: (data) => ({ kind: 'update', item: JSON.parse(data) as TestJob }),
      loadFailureKey: 'sync.loadFailed',
    };

    await act(async () => {
      root.render(<DetailProbe id="job-1" adapter={adapter} onItem={onItem} />);
      await Promise.resolve();
    });

    expect(latest.loading).toBe(false);
    expect(latest.item).toEqual({ id: 'job-1', status: 'PENDING', label: 'normalized:raw' });

    await act(async () => {
      sseHandlers?.onEvent('job', JSON.stringify({ id: 'job-1', status: 'RUNNING', label: 'streamed' }));
    });

    expect(latest.item).toEqual({ id: 'job-1', status: 'RUNNING', label: 'streamed' });
    expect(onItem).toHaveBeenCalledTimes(2);
  });

  it('treats a deleted stream frame as authoritative over an in-flight snapshot', async () => {
    const snapshot = deferred<ApiJsonResult<TestJob>>();
    let snapshotSignal: AbortSignal | undefined;
    const adapter: LiveTransferDetailAdapter<TestJob> = {
      fetchSnapshot: (_id, signal) => {
        snapshotSignal = signal;
        return snapshot.promise;
      },
      streamUrl: () => '/api/job/stream',
      eventName: 'jobs',
      decodeFrame: decodeJobListDetailFrame,
      loadFailureKey: 'sync.loadFailed',
    };

    await act(async () => {
      root.render(<DetailProbe id="job-1" adapter={adapter} />);
    });

    await act(async () => {
      sseHandlers?.onEvent('jobs', '[]');
      snapshot.resolve(okResult({ id: 'job-1', status: 'RUNNING', label: 'stale' }));
      await Promise.resolve();
    });

    expect(latest.loading).toBe(false);
    expect(latest.item).toBeNull();
    expect(latest.error).toBe('');
    expect(snapshotSignal?.aborted).toBe(true);
  });

  it('retains the last stable item when a stream frame is malformed or ignored', async () => {
    const adapter: LiveTransferDetailAdapter<TestJob> = {
      fetchSnapshot: () => Promise.resolve(okResult({ id: 'job-1', status: 'RUNNING', label: 'stable' })),
      streamUrl: (id) => `/api/job/${id}/stream`,
      eventName: 'job',
      decodeFrame: (data) => {
        if (data === 'ignore-me') return { kind: 'ignore' };
        return { kind: 'update', item: JSON.parse(data) as TestJob };
      },
      loadFailureKey: 'sync.loadFailed',
    };

    await act(async () => {
      root.render(<DetailProbe id="job-1" adapter={adapter} />);
      await Promise.resolve();
    });

    await act(async () => {
      sseHandlers?.onEvent('job', 'not-valid-json');
      sseHandlers?.onEvent('job', 'ignore-me');
    });

    expect(latest.item).toEqual({ id: 'job-1', status: 'RUNNING', label: 'stable' });
    expect(latest.error).toBe('');
  });

  it('surfaces translated API errors and network fallbacks on snapshot failure', async () => {
    const adapter: LiveTransferDetailAdapter<TestJob> = {
      fetchSnapshot: () => Promise.resolve({ ok: false, status: 403, errorCode: 'FORBIDDEN', networkError: false }),
      streamUrl: (id) => `/api/job/${id}/stream`,
      eventName: 'job',
      decodeFrame: (data) => ({ kind: 'update', item: JSON.parse(data) as TestJob }),
      loadFailureKey: 'sync.loadFailed',
    };

    await act(async () => {
      root.render(<DetailProbe id="job-1" adapter={adapter} />);
      await Promise.resolve();
    });

    expect(latest.loading).toBe(false);
    expect(latest.error).toBe(i18n.t('errors.FORBIDDEN'));

    const networkAdapter: LiveTransferDetailAdapter<TestJob> = {
      ...adapter,
      fetchSnapshot: () => Promise.resolve({ ok: false, status: 0, networkError: true }),
    };

    await act(async () => {
      root.render(<DetailProbe id="job-2" adapter={networkAdapter} />);
      await Promise.resolve();
    });

    expect(latest.loading).toBe(false);
    expect(latest.error).toBe(i18n.t('sync.loadFailed'));
  });

  it('ignores snapshot errors in ignore mode and still accepts stream updates', async () => {
    const adapter: LiveTransferDetailAdapter<TestJob> = {
      fetchSnapshot: () => Promise.reject(new Error('network blip')),
      streamUrl: (id) => `/api/job/${id}/stream`,
      eventName: 'job',
      decodeFrame: (data) => ({ kind: 'update', item: JSON.parse(data) as TestJob }),
      loadFailureKey: 'sync.loadFailed',
      snapshotErrorMode: 'ignore',
    };

    await act(async () => {
      root.render(<DetailProbe id="job-1" adapter={adapter} />);
      await Promise.resolve();
    });

    expect(latest.error).toBe('');
    expect(latest.serverUnreachable).toBe(false);

    await act(async () => {
      sseHandlers?.onEvent('job', JSON.stringify({ id: 'job-1', status: 'RUNNING', label: 'from-stream' }));
    });

    expect(latest.loading).toBe(false);
    expect(latest.item).toEqual({ id: 'job-1', status: 'RUNNING', label: 'from-stream' });
  });

  it('marks serverUnreachable and aborts on named error or retry exhaustion, then recovers on reconnect', async () => {
    const onReset = vi.fn();
    const adapter: LiveTransferDetailAdapter<TestJob> = {
      fetchSnapshot: () => Promise.resolve(okResult({ id: 'job-1', status: 'RUNNING', label: 'initial' })),
      streamUrl: (id) => `/api/job/${id}/stream`,
      eventName: 'job',
      decodeFrame: (data) => ({ kind: 'update', item: JSON.parse(data) as TestJob }),
      loadFailureKey: 'sync.loadFailed',
      abortOnNamedError: true,
      maxRetryDelayMs: 16000,
    };

    await act(async () => {
      root.render(<DetailProbe id="job-1" adapter={adapter} onReset={onReset} />);
      await Promise.resolve();
    });
    expect(onReset).toHaveBeenCalledTimes(1);

    await act(async () => {
      onRetryScheduled?.(8000);
    });
    expect(latest.serverUnreachable).toBe(false);
    expect(sseSignal?.aborted).toBe(false);

    await act(async () => {
      onRetryScheduled?.(16000);
    });
    expect(latest.serverUnreachable).toBe(true);
    expect(sseSignal?.aborted).toBe(true);

    await act(async () => {
      latest.reconnect();
      await Promise.resolve();
    });
    expect(latest.serverUnreachable).toBe(false);
    expect(onReset).toHaveBeenCalledTimes(2);
    expect(vi.mocked(connectSseLoop)).toHaveBeenCalledTimes(2);

    await act(async () => {
      sseHandlers?.onEvent('error', '');
    });
    expect(latest.serverUnreachable).toBe(true);
    expect(sseSignal?.aborted).toBe(true);
  });

  it('aborts the SSE stream when shouldStopStream matches a terminal payload', async () => {
    const adapter: LiveTransferDetailAdapter<TestJob> = {
      fetchSnapshot: () => Promise.resolve(okResult({ id: 'job-1', status: 'RUNNING', label: 'running' })),
      streamUrl: (id) => `/api/job/${id}/stream`,
      eventName: 'job',
      decodeFrame: (data) => ({ kind: 'update', item: JSON.parse(data) as TestJob }),
      loadFailureKey: 'sync.loadFailed',
      shouldStopStream: (item) => item.status === 'COMPLETED' || item.status === 'FAILED',
    };

    await act(async () => {
      root.render(<DetailProbe id="job-1" adapter={adapter} />);
      await Promise.resolve();
    });

    await act(async () => {
      sseHandlers?.onEvent('job', JSON.stringify({ id: 'job-1', status: 'COMPLETED', label: 'done' }));
    });

    expect(latest.item?.status).toBe('COMPLETED');
    expect(sseSignal?.aborted).toBe(true);
  });

  it('clears stale data and reconnects when the job id changes', async () => {
    const secondSnapshot = deferred<ApiJsonResult<TestJob>>();
    const adapter: LiveTransferDetailAdapter<TestJob> = {
      fetchSnapshot: (id) => (
        id === 'job-1'
          ? Promise.resolve(okResult({ id: 'job-1', status: 'RUNNING', label: 'first' }))
          : secondSnapshot.promise
      ),
      streamUrl: (id) => `/api/job/${id}/stream`,
      eventName: 'job',
      decodeFrame: (data) => ({ kind: 'update', item: JSON.parse(data) as TestJob }),
      loadFailureKey: 'sync.loadFailed',
    };

    await act(async () => {
      root.render(<DetailProbe id="job-1" adapter={adapter} />);
      await Promise.resolve();
    });
    expect(latest.item?.label).toBe('first');

    const firstStreamSignal = sseSignal;
    await act(async () => {
      root.render(<DetailProbe id="job-2" adapter={adapter} />);
    });

    expect(firstStreamSignal?.aborted).toBe(true);
    expect(latest.item).toBeNull();
    expect(latest.loading).toBe(true);

    await act(async () => {
      secondSnapshot.resolve(okResult({ id: 'job-2', status: 'IDLE', label: 'second' }));
      await Promise.resolve();
    });
    expect(latest.item?.label).toBe('second');
    expect(latest.loading).toBe(false);
  });
});
