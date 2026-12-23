import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import { apiJson } from '../utils/apiClient';
import { ImportBackupDialog } from './ImportBackupDialog';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

vi.mock('../contexts/useToast', () => ({ useToast: () => vi.fn() }));
vi.mock('../utils/apiClient', async () => ({
  ...await vi.importActual<typeof import('../utils/apiClient')>('../utils/apiClient'),
  apiJson: vi.fn(),
}));

const repositoryId = '11111111-2222-3333-4444-555555555555';

describe('ImportBackupDialog', () => {
  let container: HTMLDivElement;
  let root: Root;
  let requests: Array<{ url: string; body: unknown }>;
  let found: unknown[];
  let importFailure: string | null;
  const onImported = vi.fn();

  const control = (label: string) => {
    const match = Array.from(document.querySelectorAll('label')).find((candidate) => candidate.textContent === label);
    return match ? document.getElementById(match.htmlFor) as HTMLInputElement | HTMLSelectElement : null;
  };
  const enter = async (label: string, value: string) => {
    await act(async () => {
      const target = control(label)!;
      const prototype = target instanceof HTMLSelectElement ? HTMLSelectElement.prototype : HTMLInputElement.prototype;
      Object.getOwnPropertyDescriptor(prototype, 'value')?.set?.call(target, value);
      target.dispatchEvent(new Event(target instanceof HTMLSelectElement ? 'change' : 'input', { bubbles: true }));
    });
  };
  const submit = async () => {
    await act(async () => { document.querySelector<HTMLFormElement>('dialog form')!.requestSubmit(); });
  };

  beforeEach(async () => {
    requests = [];
    found = [{ repository_id: repositoryId, importable: true, copied_at: '2026-08-20T02:05:00Z' }];
    importFailure = null;
    onImported.mockReset();
    await i18n.changeLanguage('en');
    vi.mocked(apiJson).mockImplementation(async (url: string, init?: RequestInit) => {
      if (url === '/api/profiles') {
        return { ok: true as const, status: 200, data: { profiles: [{ id: 'p-1', name: 'Storage', provider: 's3' }, { id: 'p-2', name: 'Photos', provider: 'immich' }] } };
      }
      requests.push({ url, body: JSON.parse(String(init?.body)) });
      if (url.endsWith('/find')) return { ok: true as const, status: 200, data: found };
      return importFailure
        ? { ok: false as const, status: 400, networkError: false, errorCode: importFailure }
        : { ok: true as const, status: 202, data: { id: 'imported-1' } };
    });
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
    await act(async () => { root.render(<ImportBackupDialog onImported={onImported} onClose={vi.fn()} />); });
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
  });

  it('searches the folder, then imports with the passphrase', async () => {
    expect(document.body.textContent).toContain('Storage (s3)');
    expect(document.body.textContent).not.toContain('Photos (immich)');
    await submit();
    expect(requests).toEqual([]);

    await enter('Connection to the target storage', 'p-1');
    await enter('Target folder of the backup', '/Backups');
    await submit();
    const location = { target_profile_id: 'p-1', target_dir: '/Backups' };
    expect(requests).toEqual([{ url: '/api/backup/import/find', body: location }]);

    importFailure = 'BACKUP_PASSPHRASE_WRONG';
    await enter('Passphrase', 'incorrect horse battery');
    await submit();
    expect(document.body.textContent).toContain(i18n.t('errors.BACKUP_PASSPHRASE_WRONG'));
    expect(onImported).not.toHaveBeenCalled();

    importFailure = null;
    await enter('Passphrase', 'correct horse battery');
    await submit();
    expect(requests.at(-1)).toEqual({ url: '/api/backup/import', body: { ...location, repository_id: repositoryId, passphrase: 'correct horse battery' } });
    expect(onImported).toHaveBeenCalledWith('imported-1');
  });

  it.each([
    ['backup.importNothingFound', []],
    ['backup.importNoCopy', [{ repository_id: repositoryId, importable: false }]],
  ])('explains why there is nothing to import (%s)', async (message, repositories) => {
    found = repositories;
    await enter('Connection to the target storage', 'p-1');
    await submit();
    expect(document.body.textContent).toContain(i18n.t(message));
    expect(control('Passphrase')).toBeNull();
  });

  it('forgets the result and the passphrase when the folder changes', async () => {
    await enter('Connection to the target storage', 'p-1');
    await submit();
    await enter('Passphrase', 'correct horse battery');
    await enter('Target folder of the backup', '/Other');
    expect(control('Passphrase')).toBeNull();
    await submit();
    expect((control('Passphrase') as HTMLInputElement).value).toBe('');
  });
});
