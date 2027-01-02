import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import type { BackupJob, BackupRun } from '../types';
import { apiJson } from '../utils/apiClient';
import { connectSseLoop, type SseHandlers } from '../utils/sse';
import { BackupDashboard } from './BackupDashboard';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

const toast = vi.fn();
const confirmMock = vi.fn().mockResolvedValue(true);

vi.mock('../contexts/useToast', () => ({ useToast: () => toast }));
vi.mock('../contexts/useConfirm', () => ({ useConfirm: () => confirmMock }));
vi.mock('../utils/sse', () => ({ connectSseLoop: vi.fn(() => new Promise<void>(() => {})) }));
vi.mock('../utils/apiClient', async () => {
  const actual = await vi.importActual<typeof import('../utils/apiClient')>('../utils/apiClient');
  return {
    ...actual,
    apiFetch: vi.fn(),
    apiJson: vi.fn(),
    apiResponseError: vi.fn(() => Promise.resolve(null)),
  };
});

function jsonResult<T>(data: T): { ok: true; status: number; data: T } {
  return { ok: true as const, status: 200, data };
}

function createBackupJob(status: BackupJob['status'] = 'IDLE', allowed_actions: BackupJob['allowed_actions'] = []): BackupJob {
  return {
    id: 'backup-123',
    status,
    encrypted: false,
    allowed_actions,
    source_provider: 'nextcloud',
    source_url: 'https://source.example.test',
    selected_paths: ['/photos', '/documents'],
    target_provider: 's3',
    target_url: 'https://s3.example.test',
    target_dir: '/repo',
    total_files: 42,
    processed_files: 42,
    processed_bytes: 104857600, // 100 MB
    total_bytes: 104857600,
    deduplicated_bytes: 52428800, // 50 MB
    failed_files: 0,
    retention_count: 30,
    threads: 4,
    cron_expression: '0 2 * * *',
    timezone: 'Europe/Berlin',
    last_run_at: '2026-08-20T02:00:00Z',
    last_run_status: 'COMPLETED',
    error_code: null,
    created_at: '2026-08-01T00:00:00Z',
  };
}

function createBackupRuns(): BackupRun[] {
  return [
    {
      id: 'run-1',
      backup_job_id: 'backup-123',
      generation: 1,
      trigger: 'schedule',
      scheduled_local_key: '2026-08-20_02:00',
      state: 'COMPLETED',
      total_files: 42,
      processed_files: 42,
      processed_bytes: 104857600,
      total_bytes: 104857600,
      deduplicated_bytes: 52428800,
      failed_files: 0,
      started_at: '2026-08-20T02:00:00Z',
      finished_at: '2026-08-20T02:05:30Z',
      error_code: null,
      created_at: '2026-08-20T02:00:00Z',
    },
  ];
}

describe('BackupDashboard', () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await i18n.changeLanguage('de');
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
    vi.clearAllMocks();
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
  });

  it('renders overview with schedule, endpoints, and deduplication statistics', async () => {
    const job = createBackupJob('IDLE');
    const runs = createBackupRuns();

    vi.mocked(apiJson).mockImplementation(async (url: string) => {
      if (url.endsWith('/runs')) {
        return jsonResult(runs);
      }
      return jsonResult(job);
    });

    await act(async () => {
      root.render(
        <BackupDashboard
          backupId="backup-123"
          onBack={vi.fn()}
        />
      );
    });

    expect(container.textContent).toContain('backup-123');
    expect(container.textContent).toContain('nextcloud');
    expect(container.textContent).toContain('s3');
    expect(container.textContent).toContain('/photos');
    expect(container.textContent).toContain('Europe/Berlin');
    expect(container.textContent).toContain('100 MB');
    expect(container.textContent).toContain('50 MB');
    expect(container.textContent).toContain('30');
  });

  it('switches to runs tab and displays runs table', async () => {
    const job = createBackupJob('IDLE');
    const runs = createBackupRuns();

    vi.mocked(apiJson).mockImplementation(async (url: string) => {
      if (url.endsWith('/runs')) {
        return jsonResult(runs);
      }
      return jsonResult(job);
    });

    await act(async () => {
      root.render(
        <BackupDashboard
          backupId="backup-123"
          onBack={vi.fn()}
        />
      );
    });

    // Find and click the Runs tab
    const tabs = container.querySelectorAll<HTMLButtonElement>('[role="tab"]');
    expect(tabs.length).toBe(3);

    const runsTab = Array.from(tabs).find((t) => t.textContent?.includes('1') || t.id.includes('runs'));
    expect(runsTab).toBeDefined();

    await act(async () => {
      runsTab?.click();
    });

    expect(container.textContent).toContain('#1');
    expect(container.textContent).toContain('42 / 42');
  });

  it('handles run now action triggering POST /api/backup/{id}/run', async () => {
    const job = createBackupJob('IDLE', ['start', 'pause']);
    const runs = createBackupRuns();

    vi.mocked(apiJson).mockImplementation(async (url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.endsWith('/run')) {
        return jsonResult({ ok: true });
      }
      if (url.endsWith('/runs')) {
        return jsonResult(runs);
      }
      return jsonResult(job);
    });

    await act(async () => {
      root.render(
        <BackupDashboard
          backupId="backup-123"
          onBack={vi.fn()}
        />
      );
    });

    const buttons = Array.from(container.querySelectorAll<HTMLButtonElement>('button'));
    const runButton = buttons.find((b) => b.textContent?.includes('Ausführen') || b.textContent?.includes('Jetzt'));
    expect(runButton).toBeDefined();

    await act(async () => {
      runButton?.click();
    });

    expect(vi.mocked(apiJson)).toHaveBeenCalledWith(
      '/api/backup/backup-123/run',
      expect.objectContaining({ method: 'POST' })
    );
  });

  it('receives live stream update via SSE', async () => {
    const job = createBackupJob('IDLE');
    let sseHandlers: SseHandlers | undefined;

    vi.mocked(connectSseLoop).mockImplementation(async (options) => {
      sseHandlers = options.handlers;
      return new Promise<void>(() => {});
    });

    vi.mocked(apiJson).mockImplementation(async (url: string) => {
      if (url.endsWith('/runs')) return jsonResult([]);
      return jsonResult(job);
    });

    await act(async () => {
      root.render(
        <BackupDashboard
          backupId="backup-123"
          onBack={vi.fn()}
        />
      );
    });

    // Simulate stream update with RUNNING state
    const runningJob: BackupJob = {
      ...job,
      status: 'RUNNING',
      processed_files: 20,
      total_files: 42,
    };

    await act(async () => {
      sseHandlers?.onEvent?.('backup_jobs', JSON.stringify([runningJob]));
    });

    expect(container.textContent).toContain('Blöcke werden verarbeitet');
  });

  describe('controls rendered from allowed_actions', () => {
    async function renderDetail(job: BackupJob): Promise<void> {
      vi.mocked(apiJson).mockImplementation(async (url: string) => (url.endsWith('/runs') ? jsonResult([]) : jsonResult(job)));
      await act(async () => {
        root.render(<BackupDashboard backupId="backup-123" onBack={vi.fn()} />);
      });
    }

    function control(label: string): HTMLButtonElement | undefined {
      return Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((button) => button.textContent?.trim() === label);
    }

    it('enables run and pause only when the backend lists start and pause', async () => {
      await renderDetail(createBackupJob('IDLE', ['start', 'pause']));
      expect(control(i18n.t('backup.run'))?.disabled).toBe(false);
      expect(control(i18n.t('backup.pause'))?.disabled).toBe(false);
      expect(control(i18n.t('backup.resume'))).toBeUndefined();
    });

    it('shows resume instead of pause when the backend lists resume', async () => {
      await renderDetail(createBackupJob('PAUSED', ['resume']));
      const isControlDisabled = (btn?: HTMLButtonElement) => Boolean(btn?.disabled || btn?.getAttribute('aria-disabled') === 'true');
      expect(isControlDisabled(control(i18n.t('backup.resume')))).toBe(false);
      expect(control(i18n.t('backup.pause'))).toBeUndefined();
      expect(isControlDisabled(control(i18n.t('backup.run')))).toBe(true);
    });

    it('disables run and pause when the backend lists no actions, whatever the status says', async () => {
      await renderDetail(createBackupJob('IDLE', []));
      const isControlDisabled = (btn?: HTMLButtonElement) => Boolean(btn?.disabled || btn?.getAttribute('aria-disabled') === 'true');
      expect(isControlDisabled(control(i18n.t('backup.run')))).toBe(true);
      expect(isControlDisabled(control(i18n.t('backup.pause')))).toBe(true);
    });
  });

  describe('passphrase of an encrypted backup', () => {
    const oldPassphrase = 'correct horse battery staple';
    const newPassphrase = 'another battery passphrase';
    let requests: Array<{ url: string; method?: string; body: unknown }>;
    let failures: Array<{ status: number; errorCode?: string; networkError?: boolean }>;

    const button = (label: string) => Array.from(document.querySelectorAll<HTMLButtonElement>('button'))
      .find((candidate) => (candidate.getAttribute('aria-label') || candidate.textContent) === label);
    const click = async (label: string) => {
      const target = button(label);
      expect(target, label).toBeDefined();
      await act(async () => { target!.click(); });
    };
    const field = (label: string) => {
      const found = Array.from(document.querySelectorAll('label')).find((candidate) => candidate.textContent === label);
      return found ? document.getElementById(found.htmlFor) as HTMLInputElement : null;
    };
    const enter = async (label: string, value: string) => {
      await act(async () => {
        const input = field(label)!;
        Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value')?.set?.call(input, value);
        input.dispatchEvent(new Event('input', { bubbles: true }));
      });
    };
    const submit = async () => {
      await act(async () => { document.querySelector<HTMLFormElement>('dialog form')!.requestSubmit(); });
    };
    const fieldError = (label: string) => {
      const id = field(label)!.getAttribute('aria-errormessage');
      return id ? document.getElementById(id)!.textContent : null;
    };
    const fillChange = async (current: string, replacement: string, repeated = replacement) => {
      await enter('Current passphrase', current);
      await enter('New passphrase', replacement);
      await enter('Repeat new passphrase', repeated);
    };

    const open = async (overrides: Partial<BackupJob> = {}) => {
      requests = []; failures = [];
      await i18n.changeLanguage('en');
      vi.mocked(apiJson).mockImplementation(async (url: string, init?: RequestInit) => {
        if (url.includes('/passphrase')) {
          requests.push({ url, method: init?.method, body: JSON.parse(String(init?.body)) });
          const failure = failures.shift();
          return failure ? { ok: false as const, networkError: false, ...failure } : jsonResult({ success: true });
        }
        return jsonResult(url.endsWith('/runs') ? [] : { ...createBackupJob('IDLE'), encrypted: true, ...overrides });
      });
      await act(async () => { root.render(<BackupDashboard backupId="backup-123" onBack={vi.fn()} />); });
    };

    it('offers both actions only for encrypted backups that are not being deleted', async () => {
      await open({ encrypted: false });
      expect(button('Test passphrase')).toBeUndefined();
      expect(button('Change passphrase')).toBeUndefined();
    });

    it.each(['de', 'en'])('labels an unencrypted backup and explains how to move to encryption (%s)', async (language) => {
      await open({ encrypted: false });
      await act(async () => { await i18n.changeLanguage(language); });
      expect(container.textContent).toContain(i18n.t('backup.notEncrypted'));
      expect(container.textContent).toContain(i18n.t('backup.moveToEncryption'));
      expect(i18n.t('backup.moveToEncryption')).not.toContain('backup.');
      const labels = Array.from(container.querySelectorAll('button')).map((candidate) => candidate.textContent ?? '');
      expect(labels.filter((label) => /encrypt|convert|verschl|umwandeln/i.test(label))).toEqual([]);
    });

    it('does not guess the encryption of an unknown format', async () => {
      await open({ encrypted: null });
      expect(container.textContent).toContain('does not support the format of this backup');
      expect(container.textContent).not.toContain('Not encrypted');
      expect(container.textContent).not.toContain('Test passphrase');
    });

    it('labels an encrypted backup', async () => {
      await open();
      expect(container.textContent).toContain('Encrypted');
      expect(container.textContent).not.toContain('Not encrypted');
      expect(container.textContent).not.toContain(i18n.t('backup.moveToEncryption'));
    });

    it('says whether another instance could restore the backup', async () => {
      await open({ catalog_copied_at: null });
      expect(container.textContent).toContain(i18n.t('backup.recoveryCopyMissing'));
    });

    it('says that an unencrypted backup needs the database', async () => {
      await open({ encrypted: false });
      expect(container.textContent).toContain(i18n.t('backup.databaseNeeded'));
    });

    it('shows when the recovery copy was stored', async () => {
      await open({ catalog_copied_at: '2026-08-20T02:05:00Z' });
      expect(container.textContent).toContain('Recovery copy at the target:');
      expect(container.textContent).not.toContain(i18n.t('backup.recoveryCopyMissing'));
      expect(container.textContent).not.toContain(i18n.t('backup.databaseNeeded'));
      expect(container.textContent).not.toContain('too large');
    });

    it('says how many backup points the recovery copy leaves out', async () => {
      await open({ catalog_copied_at: '2026-08-20T02:05:00Z', catalog_omitted_snapshots: 3 });
      expect(container.textContent).toContain(i18n.t('backup.recoveryCopyOmitted', { count: 3 }));
    });

    it('offers only restoring and testing for an imported backup, and removes just the import', async () => {
      confirmMock.mockClear();
      await open({ imported: true, status: 'IMPORTED', cron_expression: '' });
      expect(container.textContent).toContain(i18n.t('backup.importedHint'));
      for (const label of ['Run now', 'Pause backup', 'Edit settings', 'Change passphrase', 'Delete repository']) {
        expect(button(label), label).toBeUndefined();
      }
      expect(container.textContent).not.toContain(i18n.t('backup.scheduleSummary'));
      expect(button('Test passphrase')).toBeDefined();
      await click('Remove import');
      expect(confirmMock).toHaveBeenCalledWith(expect.objectContaining({ message: i18n.t('backup.removeImportConfirm') }));
    });

    it.each([
      ['IDLE', false], ['PAUSED', false], ['DELETING', false], ['RUNNING', true], ['QUEUED', true],
    ] as const)('offers new credentials unless they are in use (%s)', async (status, disabled) => {
      await open({ status });
      expect(button('Replace credentials')!.getAttribute('aria-disabled') === 'true').toBe(disabled);
    });

    it('opens the dialog for new credentials of an imported backup', async () => {
      await open({ imported: true, status: 'IMPORTED', cron_expression: '' });
      await click('Replace credentials');
      expect(document.querySelector('dialog')!.textContent).toContain(i18n.t('backup.credentialsHint'));
    });

    it.each([true, false])('says when editing that encryption is fixed (encrypted: %s)', async (encrypted) => {
      await open({ encrypted });
      await click('Edit settings');
      const dialog = document.querySelector('dialog')!;
      expect(dialog.textContent).toContain(i18n.t(encrypted ? 'backup.encryptionFixed' : 'backup.moveToEncryption'));
      expect(dialog.querySelector('[role="switch"]')).toBeNull();
      expect(dialog.querySelector('input[type="password"]')).toBeNull();
    });

    it('disables both actions during deletion', async () => {
      await open({ status: 'DELETING' });
      expect(button('Test passphrase')!.getAttribute('aria-disabled')).toBe('true');
      expect(button('Change passphrase')!.getAttribute('aria-disabled')).toBe('true');
    });

    it('tests the passphrase and lets the user correct a wrong one', async () => {
      await open();
      await click('Test passphrase');
      await submit();
      expect(requests).toEqual([]);

      failures = [{ status: 400, errorCode: 'BACKUP_PASSPHRASE_WRONG' }];
      await enter('Passphrase', 'incorrect horse battery staple');
      await submit();
      expect(fieldError('Passphrase')).toContain('passphrase is wrong');
      expect(document.activeElement).toBe(field('Passphrase'));

      await enter('Passphrase', oldPassphrase);
      expect(fieldError('Passphrase')).toBeNull();
      await submit();
      expect(requests[1]).toEqual({ url: '/api/backup/backup-123/passphrase/test', method: 'POST', body: { passphrase: oldPassphrase } });
      expect(toast).toHaveBeenCalledWith('The passphrase opens every key of this backup.', 'success');
      expect(field('Passphrase')).toBeNull();
      expect(document.body.innerHTML).not.toContain(oldPassphrase);
    });

    it('changes the passphrase after explaining what a change does not do', async () => {
      await open();
      await click('Change passphrase');
      const text = document.querySelector('dialog')!.textContent;
      expect(text).toContain('Older copies of the Clumoove database still accept the old passphrase');
      expect(text).toContain('create a new backup job');

      await fillChange(oldPassphrase, newPassphrase);
      await submit();
      expect(requests).toEqual([{
        url: '/api/backup/backup-123/passphrase', method: 'PUT',
        body: { current_passphrase: oldPassphrase, new_passphrase: newPassphrase },
      }]);
      expect(toast).toHaveBeenCalledWith('The passphrase was changed.', 'success');
      expect(document.querySelector('dialog form')).toBeNull();
    });

    it('checks the new passphrase before sending it', async () => {
      await open();
      await click('Change passphrase');
      await fillChange(oldPassphrase, '🔑🔑🔑🔑🔑🔑');
      await submit();
      expect(fieldError('New passphrase')).toBe('Use at least 12 characters.');
      expect(document.activeElement).toBe(field('New passphrase'));

      await fillChange(oldPassphrase, newPassphrase, `${newPassphrase}x`);
      await submit();
      expect(fieldError('New passphrase')).toBeNull();
      expect(fieldError('Repeat new passphrase')).toBe('The two passphrases do not match.');
      expect(requests).toEqual([]);

      await enter('Repeat new passphrase', newPassphrase);
      expect(fieldError('Repeat new passphrase')).toBeNull();
    });

    it('keeps the entries when the current passphrase is wrong', async () => {
      await open();
      await click('Change passphrase');
      failures = [{ status: 400, errorCode: 'BACKUP_PASSPHRASE_WRONG' }];
      await fillChange('incorrect horse battery staple', newPassphrase);
      await submit();
      expect(fieldError('Current passphrase')).toContain('passphrase is wrong');
      expect(field('New passphrase')!.value).toBe(newPassphrase);
      expect(toast).not.toHaveBeenCalled();
    });

    it.each([
      [{ status: 0, networkError: true }, 'may or may not have been changed'],
      [{ status: 500, errorCode: 'INTERNAL_ERROR' }, 'may or may not have been changed'],
      [{ status: 503, errorCode: 'BACKUP_PASSPHRASE_BUSY' }, 'Try again in a moment'],
      [{ status: 409, errorCode: 'BACKUP_PASSPHRASE_CONFLICT' }, 'was not applied'],
    ])('explains a failed change: %o', async (failure, message) => {
      await open();
      await click('Change passphrase');
      failures = [failure];
      await fillChange(oldPassphrase, newPassphrase);
      await submit();
      expect(document.querySelector('dialog [role="alert"]')!.textContent).toContain(message);
    });

    it('forgets the entries when the dialog closes', async () => {
      await open();
      await click('Test passphrase');
      await enter('Passphrase', oldPassphrase);
      await click('Cancel');
      await click('Test passphrase');
      expect(field('Passphrase')!.value).toBe('');
    });
  });

  it('shows waiting for provider limit banner with next attempt time for rate-limited mail backup', async () => {
    await i18n.changeLanguage('en');
    const resumeAfter = '2026-08-21T06:00:00Z';
    const job: BackupJob = {
      ...createBackupJob('WAITING_RATE_LIMIT', ['pause']),
      source_provider: 'gmail',
      resource_type: 'mails',
      resume_after: resumeAfter,
    };

    vi.mocked(apiJson).mockImplementation(async (url: string) => {
      if (url.endsWith('/runs')) {
        return jsonResult([{
          ...createBackupRuns()[0],
          state: 'WAITING_RATE_LIMIT',
          resume_after: resumeAfter,
        }]);
      }
      return jsonResult(job);
    });

    await act(async () => {
      root.render(<BackupDashboard backupId="backup-123" onBack={vi.fn()} />);
    });

    expect(container.textContent).toContain('Waiting for provider limit');
    expect(container.textContent).toContain('Next attempt:');
    expect(container.textContent).toContain('Progress is preserved and the backup will resume automatically.');
  });
});
