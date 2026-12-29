import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import '../i18n';
import type { BackupJob, Migration, SyncJob } from '../types';
import { apiFetch, apiJson } from '../utils/apiClient';
import { connectSseLoop, type SseHandlers } from '../utils/sse';
import { useTransferOverview } from './useTransferOverview';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

vi.mock('../utils/sse', () => ({ connectSseLoop: vi.fn(() => new Promise<void>(() => {})) }));
vi.mock('../utils/apiClient', async () => {
  const actual = await vi.importActual<typeof import('../utils/apiClient')>('../utils/apiClient');
  return {
    ...actual,
    apiFetch: vi.fn(() => Promise.resolve(new Response(JSON.stringify([])))),
    apiJson: vi.fn(() => Promise.resolve({ ok: true, status: 200, data: [] })),
  };
});

type Deferred<T> = { promise: Promise<T>; resolve: (value: T) => void };

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((resolvePromise) => { resolve = resolvePromise; });
  return { promise, resolve };
}

function jsonResponse<T>(data: T): { ok: true; status: number; data: T } {
  return { ok: true, status: 200, data };
}

function migration(sourceUrl: string): Migration {
  return {
    id: sourceUrl, status: 'RUNNING', source_provider: 'nextcloud', source_url: sourceUrl,
    target_provider: 'nextcloud', target_url: 'https://target.example.test', processed_files: 2,
    total_files: 10, processed_bytes: 2, total_bytes: 10, created_at: '2026-01-01T00:00:00Z',
  };
}

function syncJob(sourceUrl: string): SyncJob {
  return {
    id: 'sync-1', status: 'RUNNING', direction: 'one_way', interval_minutes: 60,
    delete_propagation: false, conflict_strategy: 'OVERWRITE', source_provider: 'nextcloud',
    source_url: sourceUrl, target_provider: 'nextcloud', target_url: 'https://target.example.test',
    total_files: 10, processed_files: 2, processed_bytes: 2, total_bytes: 10, changed_files: 0,
    deleted_files: 0, failed_files: 0, last_run_at: null, last_run_status: null,
    error_message: null, created_at: '2026-01-01T00:00:00Z',
  };
}

function backupJob(sourceUrl: string): BackupJob {
  return {
    id: 'backup-1', status: 'IDLE', encrypted: false, source_provider: 'nextcloud', source_url: sourceUrl,
    target_provider: 's3', target_url: 'https://target.example.test', selected_paths: ['/data'],
    target_dir: '/backup', cron_expression: '0 2 * * *', timezone: 'UTC', retention_count: 7,
    threads: 2, total_files: 10, total_bytes: 1024, processed_files: 10, processed_bytes: 1024,
    deduplicated_bytes: 128, failed_files: 0, last_run_at: null, last_run_status: null,
    error_code: null, created_at: '2026-01-01T00:00:00Z',
  };
}

function OverviewProbe({ apiUrl = 'https://api.example.test', token = 'token', backupActive = false }: { apiUrl?: string; token?: string; backupActive?: boolean }) {
  const overview = useTransferOverview({ apiUrl, token, backupActive });
  return <output>{JSON.stringify({ migrations: overview.migrations.items, syncJobs: overview.syncJobs.items, backupJobs: overview.backups.items })}</output>;
}

function CollectionProbe() {
  const overview = useTransferOverview({ apiUrl: 'https://api.example.test', token: 'token' });
  return <>
    <button onClick={() => {
      overview.migrations.setStatus('https://migration.example.test', 'PAUSED');
      overview.syncJobs.remove('sync-1');
      overview.backups.setStatus('backup-1', 'QUEUED');
    }}>Update</button>
    <output>{JSON.stringify({
      migrations: overview.migrations.items,
      syncJobs: overview.syncJobs.items,
      backupJobs: overview.backups.items,
    })}</output>
  </>;
}

type OverviewCallbacks = {
  removeMigration: (id: string) => void;
  removeSyncJob: (id: string) => void;
  setSyncJobStatus: (id: string, status: SyncJob['status']) => void;
  setBackupJobStatus: (id: string, status: BackupJob['status']) => void;
};

function CallbackProbe({ onRender }: { onRender: (callbacks: OverviewCallbacks) => void }) {
  const overview = useTransferOverview({ apiUrl: 'https://api.example.test', token: 'token' });
  onRender({
    removeMigration: overview.migrations.remove,
    removeSyncJob: overview.syncJobs.remove,
    setSyncJobStatus: overview.syncJobs.setStatus,
    setBackupJobStatus: overview.backups.setStatus,
  });
  return null;
}

describe('useTransferOverview', () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(() => {
    vi.mocked(apiFetch).mockReset();
    vi.mocked(apiFetch).mockResolvedValue(new Response(JSON.stringify([])));
    vi.mocked(apiJson).mockReset();
    vi.mocked(connectSseLoop).mockReset();
    vi.mocked(connectSseLoop).mockImplementation(() => new Promise<void>(() => {}));
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
  });

  it('groups every transfer kind behind its collection interface', async () => {
    vi.mocked(apiJson).mockImplementation((url) => {
      if (String(url).endsWith('/api/migration')) return Promise.resolve(jsonResponse([migration('https://migration.example.test')]));
      if (String(url).endsWith('/api/sync')) return Promise.resolve(jsonResponse([syncJob('https://sync.example.test')]));
      return Promise.resolve(jsonResponse([backupJob('https://backup.example.test')]));
    });

    await act(async () => {
      root.render(<CollectionProbe />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });

    expect(container.textContent).toContain('https://migration.example.test');
    expect(container.textContent).toContain('https://sync.example.test');
    expect(container.textContent).toContain('https://backup.example.test');

    await act(async () => {
      container.querySelector('button')?.click();
    });

    expect(container.textContent).toContain('"status":"PAUSED"');
    expect(container.textContent).not.toContain('https://sync.example.test');
    expect(container.textContent).toContain('"status":"QUEUED"');
  });

  it('keeps optimistic update callbacks stable across rerenders', async () => {
    const renders: OverviewCallbacks[] = [];
    vi.mocked(apiJson).mockResolvedValue(jsonResponse([]));

    await act(async () => {
      root.render(<CallbackProbe onRender={(callbacks) => renders.push(callbacks)} />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });
    const previous = renders.at(-1)!;

    await act(async () => {
      root.render(<CallbackProbe onRender={(callbacks) => renders.push(callbacks)} />);
    });
    const current = renders.at(-1)!;

    expect(current.removeMigration).toBe(previous.removeMigration);
    expect(current.removeSyncJob).toBe(previous.removeSyncJob);
    expect(current.setSyncJobStatus).toBe(previous.setSyncJobStatus);
    expect(current.setBackupJobStatus).toBe(previous.setBackupJobStatus);
  });

  it('suppresses a stale migration snapshot after a newer stream frame', async () => {
    const snapshot = deferred<ReturnType<typeof jsonResponse<Migration[]>>>();
    const streams = new Map<string, SseHandlers>();
    let signal: AbortSignal | undefined;
    vi.mocked(apiJson).mockImplementation((url, options) => {
      if (String(url).endsWith('/api/migration')) {
        signal = options?.signal;
        return snapshot.promise;
      }
      return Promise.resolve(jsonResponse([]));
    });
    vi.mocked(connectSseLoop).mockImplementation((options) => {
      streams.set(options.url, options.handlers);
      return new Promise<void>(() => {});
    });

    await act(async () => {
      root.render(<OverviewProbe />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });
    await act(async () => {
      streams.get('/api/migration/stream')?.onEvent('migrations', JSON.stringify([migration('https://live.example.test')]));
      snapshot.resolve(jsonResponse([migration('https://stale.example.test')]));
      await Promise.resolve();
    });

    expect(container.textContent).toContain('https://live.example.test');
    expect(container.textContent).not.toContain('https://stale.example.test');
    expect(signal?.aborted).toBe(true);
  });

  it('shows a sync stream error event until the next frame', async () => {
    const streams = new Map<string, SseHandlers>();
    vi.mocked(apiJson).mockResolvedValue(jsonResponse([]));
    vi.mocked(connectSseLoop).mockImplementation((options) => {
      streams.set(options.url, options.handlers);
      return new Promise<void>(() => {});
    });
    function ErrorProbe() {
      const overview = useTransferOverview({ apiUrl: 'https://api.example.test', token: 'token' });
      return <output>{overview.syncJobs.error}</output>;
    }

    await act(async () => {
      root.render(<ErrorProbe />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });
    const stream = [...streams].find(([url]) => url.endsWith('/api/sync/stream'))?.[1];
    act(() => stream?.onEvent('error', 'INTERNAL_ERROR'));
    expect(container.textContent).not.toBe('');
    act(() => stream?.onEvent('sync_jobs', '[]'));
    expect(container.textContent).toBe('');
  });

  it('suppresses a stale sync snapshot after a newer stream frame', async () => {
    const snapshot = deferred<ReturnType<typeof jsonResponse<SyncJob[]>>>();
    const streams = new Map<string, SseHandlers>();
    let signal: AbortSignal | undefined;
    vi.mocked(apiJson).mockImplementation((url, options) => {
      if (String(url).endsWith('/api/sync')) {
        signal = options?.signal;
        return snapshot.promise;
      }
      return Promise.resolve(jsonResponse([]));
    });
    vi.mocked(connectSseLoop).mockImplementation((options) => {
      streams.set(options.url, options.handlers);
      return new Promise<void>(() => {});
    });

    await act(async () => {
      root.render(<OverviewProbe />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });
    await act(async () => {
      streams.get('/api/sync/stream')?.onEvent('sync_jobs', JSON.stringify([syncJob('https://live-sync.example.test')]));
      snapshot.resolve(jsonResponse([syncJob('https://stale-sync.example.test')]));
      await Promise.resolve();
    });

    expect(container.textContent).toContain('https://live-sync.example.test');
    expect(container.textContent).not.toContain('https://stale-sync.example.test');
    expect(signal?.aborted).toBe(true);
  });

  it('suppresses a stale backup snapshot after a newer stream frame', async () => {
    const snapshot = deferred<ReturnType<typeof jsonResponse<BackupJob[]>>>();
    const streams = new Map<string, SseHandlers>();
    let signal: AbortSignal | undefined;
    vi.mocked(apiJson).mockImplementation((url, options) => {
      if (String(url).endsWith('/api/backup')) {
        signal = options?.signal;
        return snapshot.promise;
      }
      return Promise.resolve(jsonResponse([]));
    });
    vi.mocked(connectSseLoop).mockImplementation((options) => {
      streams.set(options.url, options.handlers);
      return new Promise<void>(() => {});
    });

    await act(async () => {
      root.render(<OverviewProbe />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });
    await act(async () => {
      streams.get('/api/backup/stream')?.onEvent('backup_jobs', JSON.stringify([backupJob('https://live-backup.example.test')]));
      snapshot.resolve(jsonResponse([backupJob('https://stale-backup.example.test')]));
      await Promise.resolve();
    });

    expect(container.textContent).toContain('https://live-backup.example.test');
    expect(container.textContent).not.toContain('https://stale-backup.example.test');
    expect(signal?.aborted).toBe(true);
  });

  it('exposes current sync and backup stream updates to its caller', async () => {
    const streams = new Map<string, SseHandlers>();
    vi.mocked(apiJson).mockResolvedValue(jsonResponse([]));
    vi.mocked(connectSseLoop).mockImplementation((options) => {
      streams.set(options.url, options.handlers);
      return new Promise<void>(() => {});
    });

    await act(async () => {
      root.render(<OverviewProbe />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });
    await act(async () => {
      streams.get('/api/sync/stream')?.onEvent('sync_jobs', JSON.stringify([syncJob('https://live-sync.example.test')]));
      streams.get('/api/backup/stream')?.onEvent('backup_jobs', JSON.stringify([backupJob('https://live-backup.example.test')]));
      await Promise.resolve();
    });

    expect(container.textContent).toContain('https://live-sync.example.test');
    expect(container.textContent).toContain('https://live-backup.example.test');
  });

  it('retains all transfer collections after malformed stream frames', async () => {
    const streams = new Map<string, SseHandlers>();
    vi.mocked(apiJson).mockImplementation((url) => {
      if (String(url).endsWith('/api/migration')) return Promise.resolve(jsonResponse([migration('https://migration.example.test')]));
      if (String(url).endsWith('/api/sync')) return Promise.resolve(jsonResponse([syncJob('https://sync.example.test')]));
      return Promise.resolve(jsonResponse([backupJob('https://backup.example.test')]));
    });
    vi.mocked(connectSseLoop).mockImplementation((options) => {
      streams.set(options.url, options.handlers);
      return new Promise<void>(() => {});
    });

    await act(async () => {
      root.render(<OverviewProbe />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });
    await act(async () => {
      streams.get('/api/migration/stream')?.onEvent('migrations', 'not json');
      streams.get('/api/sync/stream')?.onEvent('sync_jobs', 'not json');
      streams.get('/api/backup/stream')?.onEvent('backup_jobs', 'not json');
    });

    expect(container.textContent).toContain('https://migration.example.test');
    expect(container.textContent).toContain('https://sync.example.test');
    expect(container.textContent).toContain('https://backup.example.test');
  });

  it('refreshes the backup snapshot when the backup tab becomes active', async () => {
    vi.mocked(apiJson).mockResolvedValue(jsonResponse([]));

    await act(async () => {
      root.render(<OverviewProbe />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });
    vi.mocked(apiJson).mockClear();

    await act(async () => {
      root.render(<OverviewProbe backupActive />);
      await Promise.resolve();
    });

    expect(apiJson).toHaveBeenCalledOnce();
    expect(apiJson).toHaveBeenCalledWith(
      'https://api.example.test/api/backup',
      expect.objectContaining({ headers: { Authorization: 'Bearer token' } }),
    );
  });

  it('applies a refresh snapshot after an earlier backup stream frame', async () => {
    const refreshSnapshot = deferred<ReturnType<typeof jsonResponse<BackupJob[]>>>();
    const streams = new Map<string, SseHandlers>();
    let backupRequests = 0;
    vi.mocked(apiJson).mockImplementation((url) => {
      if (String(url).endsWith('/api/backup')) {
        backupRequests += 1;
        return backupRequests === 1 ? Promise.resolve(jsonResponse([])) : refreshSnapshot.promise;
      }
      return Promise.resolve(jsonResponse([]));
    });
    vi.mocked(connectSseLoop).mockImplementation((options) => {
      streams.set(options.url, options.handlers);
      return new Promise<void>(() => {});
    });

    await act(async () => {
      root.render(<OverviewProbe />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });
    await act(async () => {
      streams.get('/api/backup/stream')?.onEvent('backup_jobs', JSON.stringify([backupJob('https://live-backup.example.test')]));
      root.render(<OverviewProbe backupActive />);
      refreshSnapshot.resolve(jsonResponse([backupJob('https://stale-backup.example.test')]));
      await Promise.resolve();
    });

    expect(container.textContent).toContain('https://stale-backup.example.test');
    expect(container.textContent).not.toContain('https://live-backup.example.test');
  });

  it('applies a backup stream frame delivered after a refresh', async () => {
    const streams = new Map<string, SseHandlers>();
    vi.mocked(apiJson).mockResolvedValue(jsonResponse([]));
    vi.mocked(connectSseLoop).mockImplementation((options) => {
      streams.set(options.url, options.handlers);
      return new Promise<void>(() => {});
    });

    await act(async () => {
      root.render(<OverviewProbe />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });
    await act(async () => {
      root.render(<OverviewProbe backupActive />);
      await Promise.resolve();
    });
    await act(async () => {
      streams.get('/api/backup/stream')?.onEvent('backup_jobs', JSON.stringify([backupJob('https://stream-after-refresh.example.test')]));
      await Promise.resolve();
    });

    expect(container.textContent).toContain('https://stream-after-refresh.example.test');
  });

  it('clears prior data and reconnects streams when the token changes', async () => {
    const secondMigrationSnapshot = deferred<ReturnType<typeof jsonResponse<Migration[]>>>();
    let migrationRequests = 0;
    vi.mocked(apiJson).mockImplementation((url) => {
      if (String(url).endsWith('/api/migration')) {
        migrationRequests += 1;
        return migrationRequests === 1
          ? Promise.resolve(jsonResponse([migration('https://first-account.example.test')]))
          : secondMigrationSnapshot.promise;
      }
      return Promise.resolve(jsonResponse([]));
    });

    await act(async () => {
      root.render(<OverviewProbe token="first-token" />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });
    expect(container.textContent).toContain('https://first-account.example.test');

    await act(async () => {
      root.render(<OverviewProbe token="second-token" />);
      await Promise.resolve();
    });

    expect(container.textContent).not.toContain('https://first-account.example.test');
    expect(connectSseLoop).toHaveBeenCalledTimes(6);
    expect(apiJson).toHaveBeenCalledWith(
      'https://api.example.test/api/migration',
      expect.objectContaining({ headers: { Authorization: 'Bearer second-token' } }),
    );
  });

  it('ignores a stream frame delivered after its generation is cleaned up', async () => {
    const streams = new Map<string, SseHandlers>();
    vi.mocked(apiJson).mockResolvedValue(jsonResponse([]));
    vi.mocked(connectSseLoop).mockImplementation((options) => {
      streams.set(options.url, options.handlers);
      return new Promise<void>(() => {});
    });

    await act(async () => {
      root.render(<OverviewProbe apiUrl="https://first.example.test" />);
    });
    await act(async () => {
      root.render(<OverviewProbe apiUrl="https://second.example.test" />);
    });
    await act(async () => {
      streams.get('https://first.example.test/api/migration/stream')?.onEvent('migrations', JSON.stringify([migration('https://stale-stream.example.test')]));
      await Promise.resolve();
    });

    expect(container.textContent).not.toContain('https://stale-stream.example.test');
  });
});
