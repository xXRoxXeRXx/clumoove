import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import type { Migration, SyncJob, BackupJob } from '../types';
import { MigrationsDashboard } from './MigrationsDashboard';
import { apiFetch, apiJson } from '../utils/apiClient';
import { connectSseLoop, type SseHandlers } from '../utils/sse';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

type DashboardTab = 'migrations' | 'sync' | 'backup';

interface TabNavigationCase {
  from: DashboardTab;
  key: string;
  selected: DashboardTab;
  unselected: DashboardTab;
}

vi.mock('../contexts/useConfirm', () => ({ useConfirm: () => vi.fn() }));
vi.mock('../contexts/useToast', () => ({ useToast: () => vi.fn() }));
vi.mock('../utils/sse', () => ({ connectSseLoop: vi.fn(() => new Promise<void>(() => {})) }));
vi.mock('../utils/apiClient', async () => {
  const actual = await vi.importActual<typeof import('../utils/apiClient')>('../utils/apiClient');
  return {
    ...actual,
    apiFetch: vi.fn(() => Promise.resolve({ ok: true, json: () => Promise.resolve([]) })),
    apiJson: vi.fn(() => Promise.resolve({ ok: true, status: 200, data: [] })),
  };
});

type Deferred<T> = {
  promise: Promise<T>;
  resolve: (value: T) => void;
};

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((resolvePromise) => {
    resolve = resolvePromise;
  });
  return { promise, resolve };
}

function jsonResponse<T>(data: T): { ok: true; status: number; data: T } {
  return { ok: true as const, status: 200, data };
}

function createMigration(sourceUrl: string, status: Migration['status'] = 'RUNNING'): Migration {
  return {
    id: sourceUrl, status, source_provider: 'nextcloud', source_url: sourceUrl,
    target_provider: 'nextcloud', target_url: 'https://target.example.test', processed_files: 2,
    total_files: 10, processed_bytes: 2, total_bytes: 10, created_at: '2026-01-01T00:00:00Z',
  };
}

function createSyncJob(sourceUrl: string): SyncJob {
  return {
    id: 'sync-1', status: 'RUNNING', direction: 'one_way', interval_minutes: 60,
    delete_propagation: false, conflict_strategy: 'OVERWRITE', source_provider: 'nextcloud',
    source_url: sourceUrl, target_provider: 'nextcloud', target_url: 'https://target.example.test',
    total_files: 10, processed_files: 2, processed_bytes: 2, total_bytes: 10, changed_files: 0,
    deleted_files: 0, failed_files: 0, last_run_at: null, last_run_status: null,
    error_message: null, created_at: '2026-01-01T00:00:00Z',
  };
}

function createBackupJob(id = 'backup-1'): BackupJob {
  return {
    id,
    status: 'IDLE',
    encrypted: false,
    source_provider: 'nextcloud',
    source_url: 'https://source.example.test',
    target_provider: 's3',
    target_url: 'https://target.example.test',
    selected_paths: ['/data'],
    target_dir: '/backup',
    cron_expression: '0 2 * * *',
    timezone: 'UTC',
    retention_count: 7,
    threads: 2,
    total_files: 10,
    total_bytes: 1024,
    processed_files: 10,
    processed_bytes: 1024,
    deduplicated_bytes: 128,
    failed_files: 0,
    last_run_at: null,
    last_run_status: null,
    error_code: null,
    created_at: '2026-01-01T00:00:00Z',
  };
}

describe('MigrationsDashboard tabs', () => {
  let container: HTMLDivElement;
  let root: Root;

  function getTab(tab: DashboardTab): HTMLButtonElement | null {
    return container.querySelector<HTMLButtonElement>(`#${tab}-tab`);
  }

  function expectSelection(selectedTab: DashboardTab, unselectedTab: DashboardTab): void {
    const selected = getTab(selectedTab)!;
    const unselected = getTab(unselectedTab)!;
    const panel = container.querySelector<HTMLElement>('[role="tabpanel"]')!;
    expect(selected.getAttribute('aria-selected')).toBe('true');
    expect(selected.tabIndex).toBe(0);
    expect(unselected.getAttribute('aria-selected')).toBe('false');
    expect(unselected.tabIndex).toBe(-1);
    expect(document.activeElement).toBe(selected);
    expect(panel.getAttribute('aria-labelledby')).toBe(selected.id);
  }

  function setInputValue(input: HTMLInputElement | HTMLSelectElement, value: string): void {
    const prototype = Object.getPrototypeOf(input);
    Object.getOwnPropertyDescriptor(prototype, 'value')?.set?.call(input, value);
    input.dispatchEvent(new Event('input', { bubbles: true }));
    input.dispatchEvent(new Event('change', { bubbles: true }));
  }

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    vi.mocked(apiFetch).mockReset();
    vi.mocked(apiFetch).mockResolvedValue(new Response(JSON.stringify([])));
    vi.mocked(apiJson).mockReset();
    vi.mocked(apiJson).mockResolvedValue(jsonResponse([]));
    vi.mocked(connectSseLoop).mockReset();
    vi.mocked(connectSseLoop).mockImplementation(() => new Promise<void>(() => {}));
  });

  afterEach(() => {
    act(() => root?.unmount());
    container?.remove();
  });

  it('moves selection, focus, the roving tab stop, and panel for Arrow, Home, and End keys', async () => {
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);

    await act(async () => {
      root.render(
        <MigrationsDashboard
          apiUrl="https://api.example.test"
          token="token"
          user={null}
          onStartNewMigration={vi.fn()}
          onSelectActiveMigration={vi.fn()}
        />,
      );
    });
    await act(async () => {
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });

    const cases: TabNavigationCase[] = [
      { from: 'migrations', key: 'ArrowRight', selected: 'sync', unselected: 'migrations' },
      { from: 'sync', key: 'ArrowLeft', selected: 'migrations', unselected: 'sync' },
      { from: 'sync', key: 'Home', selected: 'migrations', unselected: 'sync' },
    ];

    for (const testCase of cases) {
      const from = getTab(testCase.from)!;
      await act(async () => {
        from.focus();
        from.dispatchEvent(new KeyboardEvent('keydown', { key: testCase.key, bubbles: true }));
      });
      expectSelection(testCase.selected, testCase.unselected);
    }

    expect(container.querySelector(`input[aria-label="${i18n.t('migrations.searchLabel')}"]`)).not.toBeNull();
    expect(container.querySelector(`select[aria-label="${i18n.t('migrations.statusFilterLabel')}"]`)).not.toBeNull();
  });

  it('calls onOpenFilemanagerRoot when the Dateimanager tab is clicked or selected with End key', async () => {
    const onOpenFilemanagerRoot = vi.fn();
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);

    await act(async () => {
      root.render(
        <MigrationsDashboard
          apiUrl="https://api.example.test"
          token="token"
          user={null}
          onStartNewMigration={vi.fn()}
          onSelectActiveMigration={vi.fn()}
          onOpenFilemanagerRoot={onOpenFilemanagerRoot}
        />,
      );
    });
    await act(async () => {
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });

    const fileManagerTab = container.querySelector<HTMLButtonElement>('#filemanager-tab')!;
    expect(fileManagerTab).not.toBeNull();
    expect(fileManagerTab.textContent).toContain(i18n.t('sync.tabFileManager'));

    await act(async () => {
      fileManagerTab.click();
    });
    expect(onOpenFilemanagerRoot).toHaveBeenCalledTimes(1);

    const migrationsTab = getTab('migrations')!;
    await act(async () => {
      migrationsTab.focus();
      migrationsTab.dispatchEvent(new KeyboardEvent('keydown', { key: 'End', bubbles: true }));
    });
    expect(onOpenFilemanagerRoot).toHaveBeenCalledTimes(2);
  });

  it('shows a loading state before the initial migration snapshot resolves', async () => {
    const migrationSnapshot = deferred<ReturnType<typeof jsonResponse<Migration[]>>>();
    const syncSnapshot = deferred<ReturnType<typeof jsonResponse<SyncJob[]>>>();
    vi.mocked(apiJson).mockImplementation((url) => (
      String(url).endsWith('/api/migration') ? migrationSnapshot.promise : syncSnapshot.promise
    ));

    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<MigrationsDashboard apiUrl="https://api.example.test" token="token" user={null} onStartNewMigration={vi.fn()} onSelectActiveMigration={vi.fn()} />);
    });

    expect(container.textContent).toContain(i18n.t('migrations.loadingData'));
  });

  it('renders the empty state and lets the user start their first migration', async () => {
    const onStartNewMigration = vi.fn();
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<MigrationsDashboard apiUrl="https://api.example.test" token="token" user={null} onStartNewMigration={onStartNewMigration} onSelectActiveMigration={vi.fn()} />);
    });
    await act(async () => {
      await new Promise((resolve) => window.setTimeout(resolve, 0));
      await Promise.resolve();
    });

    const startButton = Array.from(container.querySelectorAll('button'))
      .find((button) => button.textContent === i18n.t('migrations.startFirst'))!;
    expect(container.textContent).toContain(i18n.t('migrations.noMigrations'));
    await act(async () => startButton.click());
    expect(onStartNewMigration).toHaveBeenCalledTimes(1);
  });

  it('filters migrations by search term and status', async () => {
    const running = createMigration('https://running.example.test', 'RUNNING');
    const completed = createMigration('https://completed.example.test', 'COMPLETED');
    const onSelectActiveMigration = vi.fn();
    vi.mocked(apiJson).mockImplementation((url) => Promise.resolve(
      String(url).endsWith('/api/migration') ? jsonResponse([running, completed]) : jsonResponse([]),
    ));

    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<MigrationsDashboard apiUrl="https://api.example.test" token="token" user={null} onStartNewMigration={vi.fn()} onSelectActiveMigration={onSelectActiveMigration} />);
    });
    await act(async () => {
      await new Promise((resolve) => window.setTimeout(resolve, 0));
      await Promise.resolve();
    });

    const search = container.querySelector<HTMLInputElement>(`input[aria-label="${i18n.t('migrations.searchLabel')}"]`)!;
    const statusFilter = container.querySelector<HTMLSelectElement>(`select[aria-label="${i18n.t('migrations.statusFilterLabel')}"]`)!;
    await act(async () => setInputValue(search, 'completed.example'));
    expect(container.textContent).toContain(completed.source_url);
    expect(container.textContent).not.toContain(running.source_url);

    await act(async () => {
      setInputValue(search, '');
      setInputValue(statusFilter, 'active');
    });
    expect(container.textContent).toContain(running.source_url);
    expect(container.textContent).not.toContain(completed.source_url);

    const detailButton = container.querySelector<HTMLButtonElement>(`button[aria-label="${i18n.t('migrations.sourceTarget')}"]`)!;
    await act(async () => detailButton.click());
    expect(onSelectActiveMigration).toHaveBeenCalledWith(running.id);
  });

  it('keeps newer migration stream data when the initial migration snapshot resolves late', async () => {
    const migrationSnapshot = deferred<ReturnType<typeof jsonResponse<Migration[]>>>();
    const syncSnapshot = deferred<ReturnType<typeof jsonResponse<SyncJob[]>>>();
    const streams = new Map<string, SseHandlers>();
    let migrationSignal: AbortSignal | undefined;
    vi.mocked(apiJson).mockImplementation((url, options) => {
      if (String(url).endsWith('/api/migration')) {
        migrationSignal = options?.signal;
        return migrationSnapshot.promise;
      }
      if (String(url).endsWith('/api/sync')) {
        return syncSnapshot.promise;
      }
      return Promise.resolve(jsonResponse([]));
    });
    vi.mocked(connectSseLoop).mockImplementation((options) => {
      streams.set(options.url, options.handlers);
      return new Promise<void>(() => {});
    });

    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<MigrationsDashboard apiUrl="https://api.example.test" token="token" user={null} onStartNewMigration={vi.fn()} onSelectActiveMigration={vi.fn()} />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });

    await act(async () => {
      streams.get('/api/migration/stream')?.onEvent('migrations', JSON.stringify([createMigration('https://live-migration.example.test')]));
      migrationSnapshot.resolve(jsonResponse([createMigration('https://stale-migration.example.test')]));
      syncSnapshot.resolve(jsonResponse([]));
      await Promise.resolve();
    });

    expect(container.textContent).toContain('https://live-migration.example.test');
    expect(container.textContent).not.toContain('https://stale-migration.example.test');
    expect(migrationSignal?.aborted).toBe(true);
  });

  it('keeps newer sync stream data when the initial sync snapshot resolves late', async () => {
    const migrationSnapshot = deferred<ReturnType<typeof jsonResponse<Migration[]>>>();
    const syncSnapshot = deferred<ReturnType<typeof jsonResponse<SyncJob[]>>>();
    const streams = new Map<string, SseHandlers>();
    let syncSignal: AbortSignal | undefined;
    vi.mocked(apiJson).mockImplementation((url, options) => {
      if (String(url).endsWith('/api/migration')) return migrationSnapshot.promise;
      if (String(url).endsWith('/api/sync')) {
        syncSignal = options?.signal;
        return syncSnapshot.promise;
      }
      return Promise.resolve(jsonResponse([]));
    });
    vi.mocked(connectSseLoop).mockImplementation((options) => {
      streams.set(options.url, options.handlers);
      return new Promise<void>(() => {});
    });

    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<MigrationsDashboard apiUrl="https://api.example.test" token="token" user={null} onStartNewMigration={vi.fn()} onSelectActiveMigration={vi.fn()} />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });

    await act(async () => {
      streams.get('/api/sync/stream')?.onEvent('sync_jobs', JSON.stringify([createSyncJob('https://live-sync.example.test')]));
      migrationSnapshot.resolve(jsonResponse([]));
      syncSnapshot.resolve(jsonResponse([createSyncJob('https://stale-sync.example.test')]));
      await Promise.resolve();
    });
    await act(async () => {
      getTab('sync')?.click();
    });

    expect(container.textContent).toContain('https://live-sync.example.test');
    expect(container.textContent).not.toContain('https://stale-sync.example.test');
    expect(syncSignal?.aborted).toBe(true);
  });

  it.each([
    [{ ok: false as const, status: 403, errorCode: 'FORBIDDEN', networkError: false }, () => i18n.t('errors.FORBIDDEN')],
    [{ ok: false as const, status: 403, errorCode: 'UNKNOWN', networkError: false }, () => i18n.t('errors.UNKNOWN')],
    [{ ok: false as const, status: 0, networkError: true }, () => i18n.t('sync.loadFailed')],
  ])('displays the mapped error or network fallback when loading sync jobs', async (syncResult, expectedMessageForLocale) => {
    vi.mocked(apiJson).mockImplementation((url) => {
      if (String(url).endsWith('/api/migration')) return Promise.resolve(jsonResponse([]));
      if (String(url).endsWith('/api/sync')) return Promise.resolve(syncResult);
      return Promise.resolve(jsonResponse([]));
    });

    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<MigrationsDashboard apiUrl="https://api.example.test" token="token" user={null} onStartNewMigration={vi.fn()} onSelectActiveMigration={vi.fn()} />);
    });
    await act(async () => {
      await new Promise((resolve) => window.setTimeout(resolve, 0));
      await Promise.resolve();
    });
    await act(async () => {
      getTab('sync')?.click();
    });

    expect(container.textContent).toContain(expectedMessageForLocale());
  });

  it('loads backup jobs on initial snapshot and shows the backup count badge immediately without needing to click the tab', async () => {
    const backup1 = createBackupJob('backup-1');
    const backup2 = createBackupJob('backup-2');
    vi.mocked(apiJson).mockImplementation((url) => {
      if (String(url).endsWith('/api/backup')) {
        return Promise.resolve(jsonResponse([backup1, backup2]));
      }
      return Promise.resolve(jsonResponse([]));
    });

    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);

    await act(async () => {
      root.render(
        <MigrationsDashboard
          apiUrl="https://api.example.test"
          token="token"
          user={null}
          onStartNewMigration={vi.fn()}
          onSelectActiveMigration={vi.fn()}
        />,
      );
    });
    await act(async () => {
      await new Promise((resolve) => window.setTimeout(resolve, 0));
      await Promise.resolve();
    });

    const backupTab = container.querySelector<HTMLButtonElement>('#backup-tab')!;
    expect(backupTab).not.toBeNull();
    // The backup tab should display the badge with count 2 immediately
    expect(backupTab.textContent).toContain('2');
  });

  it('refreshes backup jobs when the user enters the backup tab after initial load', async () => {
    let backupRequests = 0;
    vi.mocked(apiJson).mockImplementation((url) => {
      if (String(url).endsWith('/api/backup')) {
        backupRequests += 1;
        return Promise.resolve(jsonResponse([]));
      }
      return Promise.resolve(jsonResponse([]));
    });

    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<MigrationsDashboard apiUrl="https://api.example.test" token="token" user={null} onStartNewMigration={vi.fn()} onSelectActiveMigration={vi.fn()} />);
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });
    expect(backupRequests).toBe(1);

    await act(async () => {
      getTab('backup')?.click();
      await Promise.resolve();
    });
    expect(backupRequests).toBe(2);
  });

  describe('row controls rendered from allowed_actions', () => {
    async function renderWith(lists: { migrations?: Migration[]; syncJobs?: SyncJob[]; backups?: BackupJob[] }): Promise<void> {
      vi.mocked(apiJson).mockImplementation((url, options) => {
        if (options?.method === 'POST') return Promise.resolve(jsonResponse(undefined));
        const target = String(url);
        if (target.endsWith('/api/migration')) return Promise.resolve(jsonResponse(lists.migrations ?? []));
        if (target.endsWith('/api/sync')) return Promise.resolve(jsonResponse(lists.syncJobs ?? []));
        if (target.endsWith('/api/backup')) return Promise.resolve(jsonResponse(lists.backups ?? []));
        return Promise.resolve(jsonResponse([]));
      });
      container = document.createElement('div');
      document.body.append(container);
      root = createRoot(container);
      await act(async () => {
        root.render(<MigrationsDashboard apiUrl="https://api.example.test" token="token" user={null} onStartNewMigration={vi.fn()} onSelectActiveMigration={vi.fn()} />);
        await new Promise((resolve) => window.setTimeout(resolve, 0));
        await Promise.resolve();
      });
    }

    function control(label: string): HTMLButtonElement | null {
      return container.querySelector<HTMLButtonElement>(`button[aria-label="${label}"]`);
    }

    async function openTab(tab: DashboardTab): Promise<void> {
      await act(async () => {
        getTab(tab)?.click();
        await Promise.resolve();
      });
    }

    function getTab(tab: DashboardTab): HTMLButtonElement | null {
      return container.querySelector<HTMLButtonElement>(`#${tab}-tab`);
    }

    const isControlDisabled = (btn: HTMLButtonElement | null): boolean =>
      Boolean(btn?.disabled || btn?.getAttribute('aria-disabled') === 'true');

    it('lets the user resume a migration paused by connection loss when the backend allows it', async () => {
      await renderWith({ migrations: [{ ...createMigration('https://loss.example.test', 'PAUSED_CONNECTION_LOSS'), allowed_actions: ['resume', 'cancel'] }] });
      expect(isControlDisabled(control(i18n.t('dashboard.resume')))).toBe(false);
      expect(control(i18n.t('dashboard.pause'))).toBeNull();
    });

    it('disables the migration control when the backend allows neither pause nor resume', async () => {
      await renderWith({ migrations: [{ ...createMigration('https://verifying.example.test', 'VERIFYING'), allowed_actions: ['cancel'] }] });
      expect(isControlDisabled(control(i18n.t('dashboard.pause')))).toBe(true);
    });

    it('does not infer a migration control from the status when the backend sent no actions', async () => {
      await renderWith({ migrations: [createMigration('https://legacy.example.test', 'RUNNING')] });
      expect(isControlDisabled(control(i18n.t('dashboard.pause')))).toBe(true);
    });

    it('drops the stale actions after a successful pause until the next server frame', async () => {
      await renderWith({ migrations: [{ ...createMigration('https://running.example.test', 'RUNNING'), allowed_actions: ['pause', 'cancel'] }] });
      await act(async () => {
        control(i18n.t('dashboard.pause'))?.click();
        await Promise.resolve();
      });
      expect(vi.mocked(apiJson)).toHaveBeenCalledWith(
        '/api/migration/https%3A%2F%2Frunning.example.test/pause',
        expect.objectContaining({ method: 'POST' }),
      );
      expect(isControlDisabled(control(i18n.t('dashboard.resume')) ?? control(i18n.t('dashboard.pause')))).toBe(true);
    });

    it('renders catch-up action and deadline for completed mail migration and starts catch-up', async () => {
      await renderWith({
        migrations: [{
          ...createMigration('imaps://mail.example.test:993', 'COMPLETED'),
          source_provider: 'imap',
          target_provider: 'imap',
          selected_mails: ['/INBOX'],
          allowed_actions: ['catch_up'],
          catch_up_available_until: '2026-04-01T12:00:00Z',
        }],
      });

      const catchUpBtn = control(i18n.t('dashboard.catchUp'));
      expect(catchUpBtn).not.toBeNull();
      expect(isControlDisabled(catchUpBtn)).toBe(false);
      expect(container.textContent).toContain('2026');

      await act(async () => {
        catchUpBtn?.click();
        await Promise.resolve();
      });
      expect(vi.mocked(apiJson)).toHaveBeenCalledWith(
        '/api/migration/imaps%3A%2F%2Fmail.example.test%3A993/catch-up',
        expect.objectContaining({ method: 'POST' }),
      );
    });

    it.each([
      ['PAUSED', ['resume'] as const, 'sync.resume', false],
      ['IDLE', ['start', 'pause'] as const, 'sync.pause', false],
      ['PAUSED_CONNECTION_LOSS', [] as const, 'sync.pause', true],
    ])('renders the sync control for %s from the backend actions', async (status, actions, label, disabled) => {
      await renderWith({ syncJobs: [{ ...createSyncJob('https://sync.example.test'), status: status as SyncJob['status'], allowed_actions: [...actions] }] });
      await openTab('sync');
      expect(isControlDisabled(control(i18n.t(label)))).toBe(disabled);
    });

    it('labels every backup as encrypted or not', async () => {
      await renderWith({ backups: [{ ...createBackupJob('backup-1'), encrypted: true }, createBackupJob('backup-2')] });
      await openTab('backup');
      const rows = Array.from(container.querySelectorAll('tbody tr')).map((row) => row.textContent);
      expect(rows[0]).toContain(i18n.t('backup.encrypted'));
      expect(rows[1]).toContain(i18n.t('backup.notEncrypted'));
    });

    it('renders the backup run and pause controls from the backend actions', async () => {
      await renderWith({ backups: [{ ...createBackupJob('backup-1'), status: 'IDLE', allowed_actions: [] }, { ...createBackupJob('backup-2'), status: 'PAUSED', allowed_actions: ['resume'] }] });
      await openTab('backup');
      const runButtons = Array.from(container.querySelectorAll<HTMLButtonElement>(`button[aria-label="${i18n.t('backup.run')}"]`));
      expect(runButtons.map((button) => isControlDisabled(button))).toEqual([true, true]);
      expect(isControlDisabled(control(i18n.t('backup.resume')))).toBe(false);
      expect(isControlDisabled(control(i18n.t('backup.pause')))).toBe(true);
    });
  });
});
