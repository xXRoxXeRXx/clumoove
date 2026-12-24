import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import { apiJson } from '../utils/apiClient';
import { ReplaceCredentialsDialog } from './ReplaceCredentialsDialog';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

vi.mock('../contexts/useToast', () => ({ useToast: () => vi.fn() }));
vi.mock('../utils/apiClient', async () => ({
  ...await vi.importActual<typeof import('../utils/apiClient')>('../utils/apiClient'),
  apiJson: vi.fn(),
}));

const profiles = [
  { id: 'p-1', name: 'Cloud', provider: 'nextcloud', username: 'ada' },
  { id: 'p-2', name: 'Bucket', provider: 's3' },
];

describe('ReplaceCredentialsDialog', () => {
  let container: HTMLDivElement;
  let root: Root;
  let requests: Array<{ url: string; method?: string; body: unknown }>;
  let failure: string | null;
  const onClose = vi.fn();

  const control = (label: string) => {
    const match = Array.from(document.querySelectorAll('label')).find((candidate) => candidate.textContent === i18n.t(label));
    return match ? document.getElementById(match.htmlFor) as HTMLSelectElement : null;
  };
  const choose = async (label: string, value: string) => {
    await act(async () => {
      const target = control(label)!;
      target.value = value;
      target.dispatchEvent(new Event('change', { bubbles: true }));
    });
  };
  const submit = async () => {
    await act(async () => { document.querySelector<HTMLFormElement>('dialog form')!.requestSubmit(); });
  };
  const open = async (job: { imported?: boolean; source_provider?: string } = {}) => {
    await act(async () => {
      root.render(<ReplaceCredentialsDialog job={{ id: 'backup-1', source_provider: 'nextcloud', target_provider: 's3', ...job }} onClose={onClose} />);
    });
  };

  beforeEach(async () => {
    requests = [];
    failure = null;
    onClose.mockReset();
    await i18n.changeLanguage('en');
    vi.mocked(apiJson).mockImplementation(async (url: string, init?: RequestInit) => {
      if (url === '/api/profiles') return { ok: true as const, status: 200, data: { profiles } };
      requests.push({ url, method: init?.method, body: JSON.parse(String(init?.body)) });
      return failure
        ? { ok: false as const, status: 409, networkError: false, errorCode: failure }
        : { ok: true as const, status: 200, data: { success: true } };
    });
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
  });

  it('assigns a connection of the same provider to the chosen side', async () => {
    await open();
    expect(control('backup.credentialsConnection')!.textContent).toContain('Cloud (ada)');
    expect(control('backup.credentialsConnection')!.textContent).not.toContain('Bucket');
    await submit();
    expect(requests).toEqual([]);

    await choose('backup.credentialsConnection', 'p-1');
    await choose('backup.credentialsRole', 'target');
    expect(control('backup.credentialsConnection')!.value).toBe('');
    expect(control('backup.credentialsConnection')!.textContent).not.toContain('Cloud');
    await choose('backup.credentialsConnection', 'p-2');
    await submit();
    expect(requests).toEqual([{ url: '/api/backup/backup-1/credentials', method: 'PUT', body: { role: 'target', profile_id: 'p-2' } }]);
    expect(onClose).toHaveBeenCalled();
  });

  it('stays open and explains why a connection was refused', async () => {
    failure = 'BACKUP_ACCOUNT_MISMATCH';
    await open();
    await choose('backup.credentialsConnection', 'p-1');
    await submit();
    expect(document.body.textContent).toContain(i18n.t('errors.BACKUP_ACCOUNT_MISMATCH'));
    expect(onClose).not.toHaveBeenCalled();
  });

  it('asks to confirm the account when only its name could be compared', async () => {
    failure = 'BACKUP_ACCOUNT_UNCONFIRMED';
    await open();
    await choose('backup.credentialsConnection', 'p-1');
    expect(document.querySelector('input[type="checkbox"]')).toBeNull();
    await submit();
    expect(document.body.textContent).toContain(i18n.t('errors.BACKUP_ACCOUNT_UNCONFIRMED'));
    await submit();
    expect(requests).toHaveLength(1);

    failure = null;
    await act(async () => { document.querySelector<HTMLInputElement>('input[type="checkbox"]')!.click(); });
    await submit();
    expect(requests[1].body).toEqual({ role: 'source', profile_id: 'p-1', account_confirmed: true });
    expect(onClose).toHaveBeenCalled();
  });

  it('asks again after another connection was chosen', async () => {
    failure = 'BACKUP_ACCOUNT_UNCONFIRMED';
    await open();
    await choose('backup.credentialsConnection', 'p-1');
    await submit();
    await act(async () => { document.querySelector<HTMLInputElement>('input[type="checkbox"]')!.click(); });
    await choose('backup.credentialsRole', 'target');
    await choose('backup.credentialsConnection', 'p-2');
    expect(document.querySelector('input[type="checkbox"]')).toBeNull();
    await submit();
    expect(requests[1].body).toEqual({ role: 'target', profile_id: 'p-2' });
  });

  it('offers only the target of an imported backup', async () => {
    await open({ imported: true, source_provider: '' });
    expect(control('backup.credentialsRole')).toBeNull();
    await choose('backup.credentialsConnection', 'p-2');
    await submit();
    expect(requests[0].body).toEqual({ role: 'target', profile_id: 'p-2' });
  });

  it('says when no saved connection fits', async () => {
    await open({ source_provider: 'dropbox' });
    expect(document.body.textContent).toContain(i18n.t('backup.credentialsNoConnections', { provider: 'dropbox' }));
  });
});
