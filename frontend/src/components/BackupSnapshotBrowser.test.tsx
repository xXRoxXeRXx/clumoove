import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import { apiFetch, apiJson } from '../utils/apiClient';
import { BackupSnapshotBrowser } from './BackupSnapshotBrowser';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

vi.mock('../utils/apiClient', async () => {
  const actual = await vi.importActual<typeof import('../utils/apiClient')>('../utils/apiClient');
  return {
    ...actual,
    apiFetch: vi.fn(),
    apiJson: vi.fn(),
  };
});

function jsonResult<T>(data: T): { ok: true; status: number; data: T } {
  return { ok: true as const, status: 200, data };
}

describe('BackupSnapshotBrowser', () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
    vi.clearAllMocks();
  });

  afterEach(() => {
    act(() => {
      root.unmount();
    });
    container.remove();
  });

  const mockSnapshots = [
    {
      id: 'snapshot-1',
      state: 'READY',
      created_at: '2026-08-20T10:00:00Z',
      total_files: 5,
      total_dirs: 2,
      total_bytes: 1048576,
      omitted_unstable_count: 0,
      omitted_error_count: 0,
      integrity_state: 'VERIFIED',
    },
  ];

  const mockSnapshotItems = [
    {
      relative_path: 'Documents',
      name: 'Documents',
      is_dir: true,
      size_bytes: 0,
      mtime: null,
      state: 'AVAILABLE',
      error_code: null,
    },
    {
      relative_path: 'file.txt',
      name: 'file.txt',
      is_dir: false,
      size_bytes: 1024,
      mtime: '2026-08-20T09:00:00Z',
      state: 'AVAILABLE',
      error_code: null,
    },
  ];

  it('renders snapshots and navigates into snapshot contents', async () => {
    vi.mocked(apiJson).mockImplementation(async (url: string) => {
      if (url.endsWith('/snapshots')) {
        return jsonResult(mockSnapshots);
      }
      if (url.endsWith('/verify')) {
        return jsonResult([]);
      }
      if (url.endsWith('/restore')) {
        return jsonResult([]);
      }
      if (url.includes('/items')) {
        return jsonResult(mockSnapshotItems);
      }
      return jsonResult(null);
    });

    await act(async () => {
      root.render(
        <BackupSnapshotBrowser
          jobID="job-1"
          encrypted={false}
          onBack={vi.fn()}
        />
      );
    });

    expect(container.textContent).toContain('Browse snapshots');
    expect(container.textContent).toContain('READY');

    const snapshotButton = container.querySelector('button span strong') as HTMLElement;
    expect(snapshotButton).not.toBeNull();

    await act(async () => {
      snapshotButton.closest('button')?.click();
    });

    expect(container.textContent).toContain('Snapshot contents');
    expect(container.textContent).toContain('Documents');
    expect(container.textContent).toContain('file.txt');
  });

  it('selects paths, opens restore dialog, generates preview and consumes preview', async () => {
    vi.mocked(apiJson).mockImplementation(async (url: string, options?: RequestInit) => {
      if (url.endsWith('/snapshots')) {
        return jsonResult(mockSnapshots);
      }
      if (url.endsWith('/verify')) {
        return jsonResult([]);
      }
      if (url.endsWith('/restore')) {
        return jsonResult([]);
      }
      if (url.includes('/items')) {
        return jsonResult(mockSnapshotItems);
      }
      if (url.endsWith('/profiles')) {
        return jsonResult({
          profiles: [
            { id: 'prof-1', name: 'My Target', provider: 'nextcloud' },
          ],
        });
      }
      if (url.endsWith('/consume') && options?.method === 'POST') {
        return jsonResult({ restore_run_id: 'run-1' });
      }
      if (url.includes('/restore/previews') && options?.method === 'POST') {
        return jsonResult({ id: 'prev-1' });
      }
      if (url.endsWith('/restore/previews/prev-1')) {
        return jsonResult({
          id: 'prev-1',
          status: 'READY',
          total_files: 1,
          total_directories: 0,
          total_bytes: 1024,
          existing_file_conflicts: 0,
          mergeable_directories: 0,
          type_conflicts: 0,
          unavailable_items: 0,
          expected_skips: 0,
          expected_renames: 0,
          metadata_warnings: 0,
          conflict_examples: [],
        });
      }
      return jsonResult(null);
    });

    await act(async () => {
      root.render(
        <BackupSnapshotBrowser
          jobID="job-1"
          encrypted={false}
          onBack={vi.fn()}
        />
      );
    });

    // Enter snapshot
    const snapshotBtn = container.querySelector('button span strong')?.closest('button') as HTMLButtonElement;
    await act(async () => {
      snapshotBtn.click();
    });

    // Select file.txt
    const checkbox = container.querySelector('input[type="checkbox"][aria-label="file.txt"]') as HTMLInputElement;
    expect(checkbox).not.toBeNull();
    await act(async () => {
      checkbox.click();
    });

    // Open restore modal
    const restoreBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) => b.textContent?.includes('Restore selected (1)'))!;
    expect(restoreBtn).toBeDefined();
    await act(async () => {
      restoreBtn.click();
    });

    expect(document.body.textContent).toContain('Restore snapshot');

    // Select profile
    const profileSelect = container.querySelector('select') as HTMLSelectElement;
    await act(async () => {
      profileSelect.value = 'prof-1';
      profileSelect.dispatchEvent(new Event('change', { bubbles: true }));
    });

    // Click Preview
    const previewBtn = Array.from(container.querySelectorAll('button')).find((b) => b.textContent?.includes('Create preview'));
    expect(previewBtn).not.toBeUndefined();
    await act(async () => {
      previewBtn?.click();
    });

    expect(container.textContent).toContain('Preview is ready');

    // Click Start Restore
    const startBtn = Array.from(container.querySelectorAll('button')).find((b) => b.textContent?.includes('Start restore'));
    expect(startBtn).not.toBeUndefined();
    await act(async () => {
      startBtn?.click();
    });

    expect(container.textContent).toContain('Restore progress');
  });

  it('triggers a repository check with selected mode', async () => {
    let checkStarted = false;
    vi.mocked(apiJson).mockImplementation(async (url: string, options?: RequestInit) => {
      if (url.endsWith('/snapshots')) {
        return jsonResult(mockSnapshots);
      }
      if (url.endsWith('/verify') && options?.method === 'POST') {
        checkStarted = true;
        return jsonResult({ id: 'verify-1' });
      }
      if (url.endsWith('/verify')) {
        if (checkStarted) {
          return jsonResult([
            {
              id: 'verify-1',
              state: 'RUNNING',
              verify_mode: 'METADATA',
              byte_budget: null,
              processed_bytes: 1048576,
              total_packs: 10,
              checked_packs: 5,
              missing_packs: 0,
              damaged_packs: 0,
            },
          ]);
        }
        return jsonResult([]);
      }
      if (url.endsWith('/restore')) {
        return jsonResult([]);
      }
      return jsonResult(null);
    });

    await act(async () => {
      root.render(
        <BackupSnapshotBrowser
          jobID="job-1"
          encrypted={false}
          onBack={vi.fn()}
        />
      );
    });

    expect(container.textContent).toContain('Repository check');

    const startCheckBtn = Array.from(container.querySelectorAll('button')).find((b) => b.textContent?.includes('Start check'));
    expect(startCheckBtn).not.toBeUndefined();

    await act(async () => {
      startCheckBtn?.click();
    });

    expect(checkStarted).toBe(true);
    expect(container.textContent).toContain('METADATA');
    expect(container.textContent).toContain('RUNNING');
  });

  it.each([true, false])('says what the check of an encrypted backup proves (encrypted: %s)', async (encrypted) => {
    vi.mocked(apiJson).mockImplementation(async (url: string) => jsonResult(url.endsWith('/snapshots') ? mockSnapshots : []));
    await act(async () => { root.render(<BackupSnapshotBrowser jobID="job-1" encrypted={encrypted} onBack={vi.fn()} />); });
    expect(container.textContent?.includes('not that your passphrase is right')).toBe(encrypted);
  });

  it('downloads restore report when available in history', async () => {
    vi.mocked(apiJson).mockImplementation(async (url: string) => {
      if (url.endsWith('/snapshots')) {
        return jsonResult(mockSnapshots);
      }
      if (url.endsWith('/verify')) {
        return jsonResult([]);
      }
      if (url.endsWith('/restore')) {
        return jsonResult([
          {
            id: 'run-done',
            status: 'COMPLETED',
            total_files: 5,
            processed_files: 5,
            total_bytes: 1048576,
            processed_bytes: 1048576,
            failed_files: 0,
          },
        ]);
      }
      return jsonResult(null);
    });

    vi.mocked(apiFetch).mockResolvedValueOnce({
      ok: true,
      blob: () => Promise.resolve(new Blob(['source,target,status\nfile.txt,/file.txt,COMPLETED'], { type: 'text/csv' })),
    } as Response);

    await act(async () => {
      root.render(
        <BackupSnapshotBrowser
          jobID="job-1"
          encrypted={false}
          onBack={vi.fn()}
        />
      );
    });

    expect(container.textContent).toContain('Restore history');
    expect(container.textContent).toContain('COMPLETED');

    const reportBtn = Array.from(container.querySelectorAll('button')).find((b) => b.textContent?.includes('Download report'));
    expect(reportBtn).not.toBeUndefined();

    await act(async () => {
      reportBtn?.click();
    });

    expect(apiFetch).toHaveBeenCalledWith('/api/restore/runs/run-done/report');
  });

  it('includes box as a direct restore target and shows the refresh-token field when selected', async () => {
    let previewPayload: Record<string, unknown> | null = null;
    vi.mocked(apiJson).mockImplementation(async (url: string, options?: RequestInit) => {
      if (url.endsWith('/snapshots')) {
        return jsonResult(mockSnapshots);
      }
      if (url.endsWith('/verify') || url.endsWith('/restore')) {
        return jsonResult([]);
      }
      if (url.includes('/items')) {
        return jsonResult(mockSnapshotItems);
      }
      if (url.endsWith('/profiles')) {
        return jsonResult({ profiles: [] });
      }
      if (url.includes('/restore/previews') && options?.method === 'POST') {
        previewPayload = JSON.parse(String(options.body));
        return jsonResult({ id: 'prev-box' });
      }
      if (url.endsWith('/restore/previews/prev-box')) {
        return jsonResult({
          id: 'prev-box',
          status: 'READY',
          total_files: 1,
          total_directories: 0,
          total_bytes: 1024,
          existing_file_conflicts: 0,
          mergeable_directories: 0,
          type_conflicts: 0,
          unavailable_items: 0,
          expected_skips: 0,
          expected_renames: 0,
          metadata_warnings: 0,
          conflict_examples: [],
        });
      }
      return jsonResult(null);
    });

    await act(async () => {
      root.render(
        <BackupSnapshotBrowser
          jobID="job-1"
          encrypted={false}
          onBack={vi.fn()}
        />
      );
    });

    const snapshotBtn = container.querySelector('button span strong')?.closest('button') as HTMLButtonElement;
    await act(async () => {
      snapshotBtn.click();
    });

    const checkbox = container.querySelector('input[type="checkbox"][aria-label="file.txt"]') as HTMLInputElement;
    await act(async () => {
      checkbox.click();
    });

    const restoreBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) => b.textContent?.includes('Restore selected (1)'))!;
    await act(async () => {
      restoreBtn.click();
    });

    const directRadio = Array.from(document.querySelectorAll('label')).find((l) => l.textContent?.includes('Enter credentials'))?.querySelector('input[type="radio"]') as HTMLInputElement;
    expect(directRadio).not.toBeUndefined();
    await act(async () => {
      directRadio.click();
    });

    const providerLabel = Array.from(container.querySelectorAll('label')).find((l) => l.textContent === 'Provider');
    const providerSelect = container.querySelector(`#${providerLabel?.getAttribute('for')}`) as HTMLSelectElement;
    expect(providerSelect).not.toBeNull();
    const providerValues = Array.from(providerSelect.options).map((o) => o.value);
    expect(providerValues).toContain('box');

    await act(async () => {
      providerSelect.value = 'box';
      providerSelect.dispatchEvent(new Event('change', { bubbles: true }));
    });

    const refreshLabel = Array.from(container.querySelectorAll('label')).find((l) => l.textContent === 'OAuth refresh token');
    expect(refreshLabel).not.toBeUndefined();
    const refreshInput = container.querySelector(`#${refreshLabel?.getAttribute('for')}`) as HTMLInputElement;
    expect(refreshInput).not.toBeNull();

    const passwordLabel = Array.from(container.querySelectorAll('label')).find((l) => l.textContent === 'Password or access token');
    const passwordInput = container.querySelector(`#${passwordLabel?.getAttribute('for')}`) as HTMLInputElement;

    const setReactInputValue = (input: HTMLInputElement, value: string) => {
      const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value')?.set;
      setter?.call(input, value);
      input.dispatchEvent(new Event('input', { bubbles: true }));
      input.dispatchEvent(new Event('change', { bubbles: true }));
    };

    await act(async () => {
      setReactInputValue(passwordInput, 'box-access-token');
      setReactInputValue(refreshInput, 'box-refresh-token');
    });

    const previewBtn = Array.from(container.querySelectorAll('button')).find((b) => b.textContent?.includes('Create preview'));
    await act(async () => {
      previewBtn?.click();
    });

    expect(previewPayload).toMatchObject({
      target_provider: 'box',
      target_password: 'box-access-token',
      target_refresh_token: 'box-refresh-token',
    });
  });

  describe('starting a restore of an encrypted backup', () => {
    const passphrase = 'correct horse battery staple';
    const preview = {
      id: 'prev-1', status: 'READY', total_files: 1, total_directories: 0, total_bytes: 1024,
      existing_file_conflicts: 0, mergeable_directories: 0, type_conflicts: 0, unavailable_items: 0,
      expected_skips: 0, expected_renames: 0, metadata_warnings: 0, conflict_examples: [],
    };
    let consumeBodies: unknown[];
    let consumeResults: Array<{ status: number; errorCode: string }>;
    let previewsCreated: number;

    const button = (label: string) => Array.from(document.querySelectorAll<HTMLButtonElement>('button'))
      .find((candidate) => (candidate.getAttribute('aria-label') || candidate.textContent || '').includes(label));
    const click = async (label: string) => {
      const target = button(label);
      expect(target, label).toBeDefined();
      await act(async () => { target!.click(); });
    };
    const passphraseField = () => {
      const label = Array.from(document.querySelectorAll('label')).find((candidate) => candidate.textContent === 'Passphrase');
      return label ? document.getElementById(label.htmlFor) as HTMLInputElement : null;
    };
    const enter = async (value: string) => {
      await act(async () => {
        const input = passphraseField()!;
        Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value')?.set?.call(input, value);
        input.dispatchEvent(new Event('input', { bubbles: true }));
      });
    };
    const submit = async () => {
      await act(async () => { passphraseField()!.form!.requestSubmit(); });
    };

    const openPreview = async (encrypted: boolean) => {
      consumeBodies = []; consumeResults = []; previewsCreated = 0;
      vi.mocked(apiJson).mockImplementation(async (url: string, options?: RequestInit) => {
        if (url.endsWith('/snapshots')) return jsonResult(mockSnapshots);
        if (url.includes('/items')) return jsonResult(mockSnapshotItems);
        if (url.endsWith('/profiles')) return jsonResult({ profiles: [{ id: 'prof-1', name: 'My Target', provider: 'nextcloud' }] });
        if (url.endsWith('/consume')) {
          consumeBodies.push(options?.body ? JSON.parse(String(options.body)) : undefined);
          const refused = consumeResults.shift();
          return refused ? { ok: false as const, networkError: false, ...refused } : jsonResult({ restore_run_id: 'run-1' });
        }
        if (url.endsWith('/previews/prev-1')) return jsonResult(preview);
        if (url.endsWith('/restore/previews')) { previewsCreated += 1; return jsonResult({ id: 'prev-1' }); }
        return jsonResult([]);
      });
      await act(async () => {
        root.render(<BackupSnapshotBrowser jobID="job-1" encrypted={encrypted} onBack={vi.fn()} />);
      });
      await act(async () => { container.querySelector('button span strong')!.closest('button')!.click(); });
      await act(async () => { container.querySelector<HTMLInputElement>('input[aria-label="file.txt"]')!.click(); });
      await click('Restore selected (1)');
      expect(passphraseField()).toBeNull();
      await act(async () => {
        const select = container.querySelector('select')!;
        select.value = 'prof-1';
        select.dispatchEvent(new Event('change', { bubbles: true }));
      });
      await click('Create preview');
      expect(container.textContent).toContain('Preview is ready');
    };

    it('asks for the passphrase after the preview and sends it with the keyboard alone', async () => {
      await openPreview(true);
      expect(passphraseField()!.type).toBe('password');
      await submit();
      expect(consumeBodies).toEqual([]);

      await enter(passphrase);
      await submit();
      expect(consumeBodies).toEqual([{ passphrase }]);
      expect(container.textContent).toContain('Restore progress');
      expect(container.innerHTML).not.toContain(passphrase);
    });

    it('explains a wrong passphrase in the dialog and keeps the preview for another attempt', async () => {
      await openPreview(true);
      consumeResults = [{ status: 400, errorCode: 'BACKUP_PASSPHRASE_WRONG' }];
      await enter('incorrect horse battery staple');
      await submit();

      const field = passphraseField()!;
      expect(field.getAttribute('aria-invalid')).toBe('true');
      const message = document.getElementById(field.getAttribute('aria-errormessage')!)!;
      expect(message.textContent).toContain('passphrase is wrong');
      expect(message.getAttribute('role')).toBe('alert');
      expect(document.activeElement).toBe(field);

      await enter(passphrase);
      expect(passphraseField()!.getAttribute('aria-invalid')).toBeNull();
      await submit();
      expect(consumeBodies).toHaveLength(2);
      expect(previewsCreated).toBe(1);
      expect(container.textContent).toContain('Restore progress');
    });

    it('shows other errors inside the dialog', async () => {
      await openPreview(true);
      consumeResults = [{ status: 429, errorCode: 'RATE_LIMITED' }];
      await enter(passphrase);
      await submit();
      expect(document.querySelector('dialog [role="alert"]')!.textContent).toContain('Too many requests');
      expect(passphraseField()!.getAttribute('aria-invalid')).toBeNull();
    });

    it('stays open while the restore starts, so that a failure is seen', async () => {
      await openPreview(true);
      const answer = vi.mocked(apiJson).getMockImplementation()!;
      let refuse = () => {};
      vi.mocked(apiJson).mockImplementation((url, options) => url.endsWith('/consume')
        ? new Promise((resolve) => { refuse = () => resolve({ ok: false, networkError: false, status: 400, errorCode: 'BACKUP_PASSPHRASE_WRONG' }); })
        : answer(url, options));
      await enter('incorrect horse battery staple');
      await submit();
      await click('Close');
      expect(passphraseField()).not.toBeNull();

      await act(async () => { refuse(); });
      expect(document.querySelector('dialog')!.textContent).toContain('passphrase is wrong');
      await click('Close');
      expect(passphraseField()).toBeNull();
    });

    it('forgets the passphrase when the dialog closes', async () => {
      await openPreview(true);
      await enter(passphrase);
      await click('Show passphrase');
      expect(passphraseField()!.type).toBe('text');
      await click('Close');
      expect(passphraseField()).toBeNull();

      await click('Restore selected (1)');
      expect(passphraseField()!.value).toBe('');
      expect(passphraseField()!.type).toBe('password');
    });

    it('does not ask when the backup is not encrypted', async () => {
      await openPreview(false);
      expect(passphraseField()).toBeNull();
      await click('Start restore');
      expect(consumeBodies).toEqual([undefined]);
      expect(container.textContent).toContain('Restore progress');
    });
  });

  it('shows waiting state with next attempt time for rate-limited restore runs and allows cancelling', async () => {
    vi.mocked(apiJson).mockImplementation(async (url: string) => {
      if (url.endsWith('/snapshots')) {
        return jsonResult(mockSnapshots);
      }
      if (url.endsWith('/verify')) {
        return jsonResult([]);
      }
      if (url.endsWith('/restore')) {
        return jsonResult([
          {
            id: 'restore-rl-1',
            status: 'WAITING_RATE_LIMIT',
            total_files: 100,
            processed_files: 40,
            total_bytes: 1_000_000_000,
            processed_bytes: 400_000_000,
            failed_files: 0,
            resume_after: '2026-08-22T08:00:00Z',
          },
        ]);
      }
      return jsonResult(null);
    });

    await act(async () => {
      root.render(
        <BackupSnapshotBrowser
          jobID="job-1"
          encrypted={false}
          isMailBackup
          onBack={vi.fn()}
        />
      );
    });

    expect(container.textContent).toContain('WAITING FOR PROVIDER LIMIT');
    expect(container.textContent).toContain('Waiting for provider limit — next attempt:');
    expect(container.textContent).toContain('Cancel restore');
  });

  it('shows daily upload limit estimate when previewing a mail restore to Gmail', async () => {
    vi.mocked(apiJson).mockImplementation(async (url: string) => {
      if (url.endsWith('/snapshots')) {
        return jsonResult(mockSnapshots);
      }
      if (url.endsWith('/verify')) {
        return jsonResult([]);
      }
      if (url.endsWith('/restore')) {
        return jsonResult([]);
      }
      if (url.includes('/items')) {
        return jsonResult(mockSnapshotItems);
      }
      if (url.endsWith('/profiles')) {
        return jsonResult({
          profiles: [
            { id: 'prof-gmail', name: 'My Gmail', provider: 'gmail' },
          ],
        });
      }
      if (url.endsWith('/restore/previews')) {
        return jsonResult({ id: 'prev-gmail', status: 'QUEUED', total_files: 0, total_directories: 0, total_bytes: 0 });
      }
      if (url.endsWith('/restore/previews/prev-gmail')) {
        return jsonResult({
          id: 'prev-gmail',
          status: 'READY',
          total_files: 500,
          total_directories: 5,
          total_bytes: 2_000_000_000, // 2 GB -> 4 days at 500 MB/day
          existing_file_conflicts: 0,
          mergeable_directories: 0,
          type_conflicts: 0,
          unavailable_items: 0,
          expected_skips: 0,
          expected_renames: 0,
          metadata_warnings: 0,
          conflict_examples: [],
        });
      }
      return jsonResult(null);
    });

    await act(async () => {
      root.render(
        <BackupSnapshotBrowser
          jobID="job-1"
          encrypted={false}
          isMailBackup
          onBack={vi.fn()}
        />
      );
    });

    // Open snapshot
    const snapshotBtn = container.querySelector('button span strong') as HTMLElement;
    await act(async () => {
      snapshotBtn.closest('button')?.click();
    });

    // Select all & open restore dialog
    const buttons = () => Array.from(document.querySelectorAll('button'));
    await act(async () => {
      buttons().find((b) => b.textContent?.includes('Select entire snapshot'))?.click();
    });
    await act(async () => {
      buttons().find((b) => b.textContent?.includes('Restore selected'))?.click();
    });

    // Choose Gmail profile
    const select = document.querySelector('dialog select') as HTMLSelectElement;
    await act(async () => {
      select.value = 'prof-gmail';
      select.dispatchEvent(new Event('change', { bubbles: true }));
    });

    expect(document.querySelector('dialog')?.textContent).toContain('Provider daily transfer limit applies');
    expect(document.querySelector('dialog')?.textContent).toContain('500');

    // Run preview to get exact day estimate
    await act(async () => {
      buttons().find((b) => b.textContent?.includes('Create preview'))?.click();
    });

    expect(document.querySelector('dialog')?.textContent).toContain('~4 day(s)');
  });

  describe('mail snapshot browsing and search', () => {
    const mailRootItems = [
      {
        relative_path: 'INBOX',
        name: 'INBOX',
        is_dir: true,
        size_bytes: 0,
        mtime: null,
        state: 'AVAILABLE',
        error_code: null,
      },
      {
        relative_path: 'Sent',
        name: 'Sent',
        is_dir: true,
        size_bytes: 0,
        mtime: null,
        state: 'AVAILABLE',
        error_code: null,
      },
    ];

    const mailInboxItems = [
      {
        relative_path: 'INBOX/101-1.eml',
        name: '101-1.eml',
        is_dir: false,
        size_bytes: 2048,
        mtime: '2026-08-20T09:00:00Z',
        metadata: {
          folder: '/INBOX',
          subject: 'Quarterly Invoice',
          sender: 'billing@acme.example',
          received_at: '2026-08-20T09:00:00Z',
        },
        state: 'AVAILABLE',
        error_code: null,
      },
      {
        relative_path: 'INBOX/101-2.eml',
        name: '101-2.eml',
        is_dir: false,
        size_bytes: 512,
        mtime: '2026-08-19T12:00:00Z',
        metadata: {
          folder: '/INBOX',
          subject: '<script>alert(1)</script> Urgent',
          sender: '<img src=x onerror=alert(1)> <bad@example.test>',
          received_at: '2026-08-19T12:00:00Z',
        },
        state: 'AVAILABLE',
        error_code: null,
      },
    ];

    const setField = async (labelText: string, value: string) => {
      const label = Array.from(container.querySelectorAll('label')).find((el) => el.textContent?.trim() === labelText);
      expect(label, `missing label ${labelText}`).toBeDefined();
      const input = document.getElementById(label!.getAttribute('for')!) as HTMLInputElement;
      expect(input, `missing input for ${labelText}`).not.toBeNull();
      const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!;
      await act(async () => {
        setter.call(input, value);
        input.dispatchEvent(new Event('input', { bubbles: true }));
        input.dispatchEvent(new Event('change', { bubbles: true }));
      });
    };

    it('shows subject, sender, and date instead of technical filenames and renders markup as plain text', async () => {
      vi.mocked(apiJson).mockImplementation(async (url: string) => {
        if (url.endsWith('/snapshots')) return jsonResult(mockSnapshots);
        if (url.endsWith('/verify')) return jsonResult([]);
        if (url.endsWith('/restore')) return jsonResult([]);
        if (url.includes('/items?path=INBOX')) return jsonResult(mailInboxItems);
        if (url.includes('/items')) return jsonResult(mailRootItems);
        return jsonResult(null);
      });

      await act(async () => {
        root.render(<BackupSnapshotBrowser jobID="mail-job" encrypted={false} isMailBackup onBack={vi.fn()} />);
      });

      const snapshotBtn = container.querySelector('button span strong')!.closest('button') as HTMLButtonElement;
      await act(async () => { snapshotBtn.click(); });

      const inboxBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) => b.textContent?.includes('INBOX'))!;
      await act(async () => { inboxBtn.click(); });

      expect(container.textContent).toContain('Quarterly Invoice');
      expect(container.textContent).toContain('billing@acme.example');
      expect(container.textContent).not.toContain('101-1.eml');
      expect(container.textContent).not.toContain('101-2.eml');

      // Plain-text rendering: markup appears as literal text, never injected as DOM nodes.
      expect(container.textContent).toContain('<script>alert(1)</script> Urgent');
      expect(container.textContent).toContain('<img src=x onerror=alert(1)>');
      expect(container.querySelector('script')).toBeNull();
      expect(container.querySelector('img[onerror]')).toBeNull();
    });

    it.each([
      { selected: 'INBOX', covered: true },
      { selected: 'Sent', covered: false },
    ])('covers a labelled Gmail message by the folder on screen when $selected is selected', async ({ selected, covered }) => {
      // Stored below Sent, but shown in INBOX because of its label.
      const labelled = { ...mailInboxItems[0], relative_path: 'Sent/101-1.eml' };
      vi.mocked(apiJson).mockImplementation(async (url: string) => {
        if (url.endsWith('/snapshots')) return jsonResult(mockSnapshots);
        if (url.includes('/items?path=INBOX')) return jsonResult([labelled]);
        if (url.includes('/items')) return jsonResult(mailRootItems);
        return jsonResult([]);
      });

      await act(async () => {
        root.render(<BackupSnapshotBrowser jobID="mail-job" encrypted={false} isMailBackup onBack={vi.fn()} />);
      });
      await act(async () => { container.querySelector('button span strong')!.closest('button')!.click(); });
      await act(async () => { container.querySelector<HTMLInputElement>(`input[aria-label="${selected}"]`)!.click(); });
      const inboxBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) => b.textContent?.includes('INBOX'))!;
      await act(async () => { inboxBtn.click(); });

      const message = container.querySelector<HTMLInputElement>('input[aria-label="Quarterly Invoice"]')!;
      expect(message.checked).toBe(covered);
      expect(message.disabled).toBe(covered);
    });

    it('searches by combined subject, sender, and period with pagination, and restores folder + single message together', async () => {
      const searchRequests: Array<Record<string, unknown>> = [];
      let previewPayload: Record<string, unknown> | null = null;

      vi.mocked(apiJson).mockImplementation(async (url: string, options?: RequestInit) => {
        if (url.endsWith('/snapshots')) return jsonResult(mockSnapshots);
        if (url.endsWith('/verify')) return jsonResult([]);
        if (url.endsWith('/restore')) return jsonResult([]);
        if (url.includes('/items')) return jsonResult(mailRootItems);
        if (url.endsWith('/search') && options?.method === 'POST') {
          const parsed = JSON.parse(String(options.body || '{}')) as Record<string, unknown>;
          searchRequests.push(parsed);
          if ((parsed.offset as number) === 0) {
            return jsonResult({
              items: [mailInboxItems[0]],
              limit: 50,
              offset: 0,
              has_more: true,
            });
          }
          return jsonResult({
            items: [
              {
                relative_path: 'Archive/303-9.eml',
                name: '303-9.eml',
                is_dir: false,
                size_bytes: 1024,
                mtime: '2026-08-18T08:00:00Z',
                metadata: {
                  folder: '/Archive',
                  subject: 'Older Invoice',
                  sender: 'billing@acme.example',
                  received_at: '2026-08-18T08:00:00Z',
                },
                state: 'AVAILABLE',
                error_code: null,
              },
            ],
            limit: 50,
            offset: 1,
            has_more: false,
          });
        }
        if (url.endsWith('/profiles')) {
          return jsonResult({
            profiles: [{ id: 'mail-prof-1', name: 'Target Mailbox', provider: 'imap' }],
          });
        }
        if (url.includes('/restore/previews') && options?.method === 'POST') {
          previewPayload = JSON.parse(String(options.body || '{}')) as Record<string, unknown>;
          return jsonResult({ id: 'prev-mail-1' });
        }
        if (url.endsWith('/restore/previews/prev-mail-1')) {
          return jsonResult({
            id: 'prev-mail-1',
            status: 'READY',
            total_files: 2,
            total_directories: 1,
            total_bytes: 3072,
            existing_file_conflicts: 0,
            mergeable_directories: 0,
            type_conflicts: 0,
            unavailable_items: 0,
            expected_skips: 0,
            expected_renames: 0,
            metadata_warnings: 0,
            conflict_examples: [],
          });
        }
        return jsonResult(null);
      });

      await act(async () => {
        root.render(<BackupSnapshotBrowser jobID="mail-job" encrypted={false} isMailBackup onBack={vi.fn()} />);
      });

      const snapshotBtn = container.querySelector('button span strong')!.closest('button') as HTMLButtonElement;
      await act(async () => { snapshotBtn.click(); });

      // Select the "Sent" folder in browse view.
      const sentCheckbox = container.querySelector('input[type="checkbox"][aria-label="Sent"]') as HTMLInputElement;
      expect(sentCheckbox).not.toBeNull();
      await act(async () => { sentCheckbox.click(); });

      // Search with combined subject, sender, and period.
      await setField('Subject', 'Invoice');
      await setField('Sender', 'billing@acme.example');
      await setField('From', '2026-08-01');
      await setField('To', '2026-08-31');

      const searchForm = container.querySelector('form[aria-label="Search messages"]') as HTMLFormElement;
      expect(searchForm).not.toBeNull();
      await act(async () => {
        searchForm.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
      });

      expect(searchRequests).toHaveLength(1);
      expect(searchRequests[0]).toEqual({
        subject: 'Invoice',
        sender: 'billing@acme.example',
        from: '2026-08-01',
        to: '2026-08-31',
        limit: 50,
        offset: 0,
      });
      expect(container.textContent).toContain('Quarterly Invoice');
      expect(container.textContent).not.toContain('101-1.eml');

      // Load next page.
      const loadMoreBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) => b.textContent?.trim() === 'Load more')!;
      expect(loadMoreBtn).toBeDefined();
      await act(async () => { loadMoreBtn.click(); });

      expect(searchRequests).toHaveLength(2);
      expect(searchRequests[1].offset).toBe(1);
      expect(container.textContent).toContain('Older Invoice');

      // Select a single message from search results alongside the already-selected "Sent" folder.
      const msgCheckbox = container.querySelector('input[type="checkbox"][aria-label="Quarterly Invoice"]') as HTMLInputElement;
      expect(msgCheckbox).not.toBeNull();
      await act(async () => { msgCheckbox.click(); });

      // Open restore dialog and create preview.
      const restoreBtn = Array.from(container.querySelectorAll<HTMLButtonElement>('button')).find((b) => b.textContent?.includes('Restore selected (2)'))!;
      expect(restoreBtn).toBeDefined();
      await act(async () => { restoreBtn.click(); });

      const profileSelect = document.querySelector('dialog select') as HTMLSelectElement;
      await act(async () => {
        profileSelect.value = 'mail-prof-1';
        profileSelect.dispatchEvent(new Event('change', { bubbles: true }));
      });

      const previewBtn = Array.from(document.querySelectorAll<HTMLButtonElement>('dialog button')).find((b) => b.textContent?.includes('Create preview'))!;
      await act(async () => { previewBtn.click(); });

      expect(previewPayload).not.toBeNull();
      expect(previewPayload!.selected_paths).toEqual(['Sent', 'INBOX/101-1.eml']);
    });
  });
});
