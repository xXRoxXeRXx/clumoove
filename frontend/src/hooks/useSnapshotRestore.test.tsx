import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import { apiJson } from '../utils/apiClient';
import { useSnapshotRestore } from './useSnapshotRestore';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

vi.mock('../utils/apiClient', async () => ({
  ...await vi.importActual<typeof import('../utils/apiClient')>('../utils/apiClient'),
  apiJson: vi.fn(),
}));

const passphrase = 'correct horse battery staple';
const previewUrl = '/api/restore/previews/prev-1';
const runUrl = '/api/restore/runs/run-1';
const historyUrl = '/api/restore';
const ok = (data: unknown) => ({ ok: true as const, status: 200, data });
const preview = (status: string) => ({
  id: 'prev-1', status, total_files: 1, total_directories: 0, total_bytes: 1024,
  existing_file_conflicts: 0, mergeable_directories: 0, type_conflicts: 0, unavailable_items: 0,
  expected_skips: 0, expected_renames: 0, metadata_warnings: 0, conflict_examples: [],
});
const run = (status: string) => ({
  id: 'run-1', status, total_files: 1, processed_files: 0, total_bytes: 1024, processed_bytes: 0, failed_files: 0,
});

describe('useSnapshotRestore', () => {
  let root: Root;
  let latest: ReturnType<typeof useSnapshotRestore>;
  let answers: Record<string, unknown>;
  let onError: ReturnType<typeof vi.fn<(message: string) => void>>;

  function Probe({ encrypted, isMailBackup = false }: { encrypted: boolean; isMailBackup?: boolean }) {
    latest = useSnapshotRestore({ jobID: 'job-1', encrypted, isMailBackup, onError });
    return null;
  }
  const mount = async (encrypted = false, isMailBackup = false) => {
    await act(async () => { root.render(<Probe encrypted={encrypted} isMailBackup={isMailBackup} />); });
  };
  const advance = async (ms: number) => { await act(async () => { await vi.advanceTimersByTimeAsync(ms); }); };
  const calls = (url: string) => vi.mocked(apiJson).mock.calls.filter(([called]) => called === url);
  const createPreview = async () => {
    await act(async () => { latest.changeOpen(true); });
    await act(async () => { latest.updateForm({ targetProfileID: 'prof-1' }); });
    await act(async () => { await latest.createPreview('snap-1', ['file.txt']); });
  };
  const enterPassphrase = async () => { await act(async () => { latest.passphraseField.onChange(passphrase); }); };
  const start = async () => {
    let started = false;
    await act(async () => { started = await latest.start(); });
    return started;
  };

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    vi.useFakeTimers();
    vi.clearAllMocks();
    onError = vi.fn<(message: string) => void>();
    answers = {
      [historyUrl]: [],
      '/api/backup/job-1/snapshots/snap-1/restore/previews': { id: 'prev-1' },
      [previewUrl]: preview('READY'),
      [`${previewUrl}/consume`]: { restore_run_id: 'run-1' },
      [runUrl]: run('RUNNING'),
    };
    vi.mocked(apiJson).mockImplementation(async (url) => ok(answers[url] ?? null));
    root = createRoot(document.createElement('div'));
  });

  afterEach(() => {
    act(() => root.unmount());
    vi.useRealTimers();
  });

  it('updates the preview until it is ready', async () => {
    answers[previewUrl] = preview('RUNNING');
    await mount();
    await createPreview();
    expect(latest.canStart).toBe(false);

    answers[previewUrl] = preview('READY');
    await advance(1500);
    expect(latest.preview?.status).toBe('READY');
    expect(latest.canStart).toBe(true);

    await advance(15_000);
    expect(calls(previewUrl)).toHaveLength(2);
  });

  it('drops a preview answer that arrives after the preview was cancelled', async () => {
    answers[previewUrl] = preview('RUNNING');
    await mount();
    await createPreview();
    let answer = () => {};
    vi.mocked(apiJson).mockImplementationOnce(() => new Promise((resolve) => { answer = () => resolve(ok(preview('READY'))); }));
    await advance(1500);
    await act(async () => { await latest.cancelPreview(); });
    await act(async () => { answer(); });
    expect(latest.preview).toBeNull();
  });

  it('updates a started run and the history until both end', async () => {
    await mount();
    await createPreview();
    answers[historyUrl] = [run('RUNNING')];
    expect(await start()).toBe(true);
    expect(latest.preview).toBeNull();
    expect(latest.run?.status).toBe('QUEUED');
    expect(latest.history.map((entry) => entry.id)).toEqual(['run-1']);

    await advance(1500);
    expect(latest.run?.status).toBe('RUNNING');

    answers[runUrl] = run('COMPLETED');
    answers[historyUrl] = [run('COMPLETED')];
    await advance(1500);
    expect(latest.run?.status).toBe('COMPLETED');
    expect(latest.history[0].status).toBe('COMPLETED');

    vi.mocked(apiJson).mockClear();
    await advance(15_000);
    expect(apiJson).not.toHaveBeenCalled();
  });

  it('stops all updates on unmount', async () => {
    await mount();
    await createPreview();
    await start();
    act(() => root.unmount());
    vi.mocked(apiJson).mockClear();
    await advance(15_000);
    expect(apiJson).not.toHaveBeenCalled();
  });

  it('forgets direct credentials once the preview exists', async () => {
    await mount();
    await act(async () => { latest.updateForm({ targetMode: 'direct', directProvider: 'box', directPassword: 'access', directRefreshToken: 'refresh' }); });
    await act(async () => { await latest.createPreview('snap-1', ['file.txt']); });
    expect(latest.preview?.id).toBe('prev-1');
    expect(latest.form).toMatchObject({ directPassword: '', directRefreshToken: '' });
  });

  it('reports a refused preview', async () => {
    await mount();
    await act(async () => { latest.updateForm({ targetProfileID: 'prof-1' }); });
    vi.mocked(apiJson).mockResolvedValueOnce({ ok: false, networkError: false, status: 429, errorCode: 'RATE_LIMITED' });
    await act(async () => { await latest.createPreview('snap-1', ['file.txt']); });
    expect(onError).toHaveBeenLastCalledWith(expect.stringContaining('Too many requests'));
    expect(latest.preview).toBeNull();
    expect(latest.previewLoading).toBe(false);
  });

  describe('passphrase of an encrypted backup', () => {
    beforeEach(async () => {
      await mount(true);
      await createPreview();
      expect(latest.canStart).toBe(false);
      await enterPassphrase();
      expect(latest.canStart).toBe(true);
    });

    it('is sent and forgotten when the restore starts', async () => {
      expect(await start()).toBe(true);
      expect(JSON.parse(String(calls(`${previewUrl}/consume`)[0][1]!.body))).toEqual({ passphrase });
      expect(latest.passphraseField.value).toBe('');
    });

    it('is kept with the preview when the start is refused', async () => {
      vi.mocked(apiJson).mockResolvedValueOnce({ ok: false, networkError: false, status: 429, errorCode: 'RATE_LIMITED' });
      expect(await start()).toBe(false);
      expect(latest.startError).toContain('Too many requests');
      expect(latest.passphraseField.value).toBe(passphrase);
      expect(latest.preview?.id).toBe('prev-1');
    });

    it('is forgotten when the dialog closes', async () => {
      await act(async () => { latest.changeOpen(false); });
      expect(latest.open).toBe(false);
      expect(latest.passphraseField.value).toBe('');
    });

    it('is forgotten when the preview is cancelled', async () => {
      await act(async () => { await latest.cancelPreview(); });
      expect(latest.preview).toBeNull();
      expect(latest.passphraseField.value).toBe('');
    });
  });

  describe('mail backup restore defaults', () => {
    it('uses localized dated folder, SKIP strategy, 4 threads, and filters to mailbox profiles', async () => {
      vi.setSystemTime(new Date('2027-01-02T10:00:00Z'));
      answers['/api/profiles'] = {
        profiles: [
          { id: 'p-nc', name: 'Cloud', provider: 'nextcloud' },
          { id: 'p-imap', name: 'Work Mail', provider: 'imap' },
          { id: 'p-gmail', name: 'Gmail', provider: 'gmail' },
          { id: 'p-immich', name: 'Photos', provider: 'immich' },
        ],
      };

      await i18n.changeLanguage('en');
      await mount(false, true);
      expect(latest.form.targetRoot).toBe('/Restored 2027-01-02');
      expect(latest.form.strategy).toBe('SKIP');
      expect(latest.form.threads).toBe(4);
      expect(latest.form.directProvider).toBe('imap');

      await act(async () => { latest.changeOpen(true); });
      expect(latest.profiles.map((p) => p.id)).toEqual(['p-imap', 'p-gmail']);
    });

    it('uses German dated folder when language is de', async () => {
      vi.setSystemTime(new Date('2027-01-02T10:00:00Z'));
      await i18n.changeLanguage('de');
      await mount(false, true);
      expect(latest.form.targetRoot).toBe('/Wiederhergestellt 2027-01-02');
      expect(latest.form.mailRestoreMode).toBe('dated');
    });

    it('supports original folders mode with editable special folder mapping', async () => {
      vi.setSystemTime(new Date('2027-01-02T10:00:00Z'));
      answers['/api/backup/job-1/snapshots/snap-1/restore/mail-folders'] = {
        success: true,
        source_folders: [
          { path: '/INBOX', name: 'INBOX', role: 'inbox' },
          { path: '/Sent', name: 'Sent', role: 'sent' },
          { path: '/Projects', name: 'Projects' },
        ],
        target_folders: [
          { path: '/INBOX', name: 'INBOX', role: 'inbox' },
          { path: '/Gesendete Objekte', name: 'Gesendete Objekte', role: 'sent' },
        ],
        default_mapping: {
          '/INBOX': '/INBOX',
          '/Sent': '/Gesendete Objekte',
          '/Projects': '/Projects',
        },
      };

      await i18n.changeLanguage('en');
      await mount(false, true);
      await act(async () => { latest.changeOpen(true); });
      await act(async () => { latest.updateForm({ targetProfileID: 'p-imap', mailRestoreMode: 'original' }); });

      await act(async () => { await latest.loadMailFolders('snap-1', ['']); });
      expect(latest.mailMapping).toEqual({
        '/INBOX': '/INBOX',
        '/Sent': '/Gesendete Objekte',
        '/Projects': '/Projects',
      });

      await act(async () => { latest.updateMailMapping('/Projects', '/Archive/Projects'); });
      await act(async () => { await latest.createPreview('snap-1', ['']); });

      const previewCalls = calls('/api/backup/job-1/snapshots/snap-1/restore/previews');
      expect(previewCalls).toHaveLength(1);
      const sentPayload = JSON.parse(String(previewCalls[0][1]!.body));
      expect(sentPayload.target_root).toBe('/');
      expect(sentPayload.mail_folder_mapping).toEqual({
        '/INBOX': '/INBOX',
        '/Sent': '/Gesendete Objekte',
        '/Projects': '/Archive/Projects',
      });
    });

    it('uses dated folder and omits mail_folder_mapping in dated mode', async () => {
      vi.setSystemTime(new Date('2027-01-02T10:00:00Z'));
      await i18n.changeLanguage('en');
      await mount(false, true);
      await act(async () => { latest.changeOpen(true); });
      await act(async () => { latest.updateForm({ targetProfileID: 'p-imap' }); });
      await act(async () => { await latest.createPreview('snap-1', ['']); });

      const previewCalls = calls('/api/backup/job-1/snapshots/snap-1/restore/previews');
      expect(previewCalls).toHaveLength(1);
      const sentPayload = JSON.parse(String(previewCalls[0][1]!.body));
      expect(sentPayload.target_root).toBe('/Restored 2027-01-02');
      expect(sentPayload.mail_folder_mapping).toBeUndefined();
    });
  });
});
