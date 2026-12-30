import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import type { SyncJob } from '../types';
import { apiJson } from '../utils/apiClient';
import { EditSyncModal } from './EditSyncModal';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

vi.mock('../utils/apiClient', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../utils/apiClient')>();
  return { ...actual, apiJson: vi.fn() };
});

const job: SyncJob = {
  id: 'sync-1',
  status: 'IDLE',
  direction: 'one_way',
  interval_minutes: 15,
  delete_propagation: false,
  conflict_strategy: 'SKIP',
  source_provider: 'nextcloud',
  source_url: 'https://source.example.test',
  target_provider: 'nextcloud',
  target_url: 'https://target.example.test',
  selected_paths: [],
  target_dir: '/',
  total_files: 0,
  processed_files: 0,
  processed_bytes: 0,
  total_bytes: 0,
  changed_files: 0,
  deleted_files: 0,
  failed_files: 0,
  last_run_at: null,
  last_run_status: null,
  error_message: null,
  created_at: '2026-01-01T00:00:00Z',
};

const jsonResponse = <T,>(data: T) =>
  ({ ok: true as const, status: 200, data });

describe('EditSyncModal root scope', () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    vi.mocked(apiJson).mockReset();
    vi.mocked(apiJson).mockImplementation((url) => {
      if (String(url).includes('/browse')) {
        return Promise.resolve(jsonResponse({ success: true, items: [{ name: 'Projects', path: '/Projects', is_dir: true, size: 0 }] }));
      }
      return Promise.resolve(jsonResponse({ success: true }));
    });
  });

  afterEach(() => {
    act(() => root?.unmount());
    container?.remove();
  });

  it('keeps an existing whole-root scope when only the interval changes', async () => {
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);

    await act(async () => {
      root.render(<EditSyncModal job={job} onClose={vi.fn()} onSuccess={vi.fn()} />);
      await new Promise((resolve) => setTimeout(resolve, 0));
    });

    const rootScope = container.querySelector<HTMLButtonElement>('button[aria-label="Entire source root (/)"]');
    expect(rootScope?.getAttribute('aria-pressed')).toBe('true');

    const interval = container.querySelector<HTMLSelectElement>('select');
    expect(interval).not.toBeNull();
    const valueSetter = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, 'value')?.set;
    await act(async () => {
      valueSetter?.call(interval, '30');
      interval?.dispatchEvent(new Event('change', { bubbles: true }));
    });

    const save = Array.from(container.querySelectorAll('button')).find((button) => button.textContent?.includes('Save Changes'));
    expect(save).toBeDefined();
    await act(async () => {
      save?.click();
    });

    const scopeCall = vi.mocked(apiJson).mock.calls.find(([url]) => String(url).includes('/scope'));
    expect(scopeCall).toBeDefined();
    expect(JSON.parse(String(scopeCall?.[1]?.body))).toMatchObject({ selected_paths: [] });

    const scheduleCall = vi.mocked(apiJson).mock.calls.find(([url]) => String(url).includes('/schedule'));
    expect(scheduleCall).toBeDefined();
    expect(JSON.parse(String(scheduleCall?.[1]?.body))).toEqual({ interval_minutes: 30 });
  });

  it('shows and keeps an interval that is no longer offered', async () => {
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);

    await act(async () => {
      root.render(<EditSyncModal job={{ ...job, interval_minutes: 90 }} onClose={vi.fn()} onSuccess={vi.fn()} />);
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    expect(container.querySelector<HTMLSelectElement>('select')?.value).toBe('90');

    await act(async () => {
      Array.from(container.querySelectorAll('button')).find((button) => button.textContent?.includes('Save Changes'))?.click();
    });
    const urls = vi.mocked(apiJson).mock.calls.map(([url]) => String(url));
    expect(urls.some((url) => url.includes('/scope'))).toBe(true);
    expect(urls.some((url) => url.includes('/schedule'))).toBe(false);
  });

  it('rejects an empty selection instead of saving the whole root', async () => {
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);

    await act(async () => {
      root.render(<EditSyncModal job={job} onClose={vi.fn()} onSuccess={vi.fn()} />);
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    await act(async () => {
      container.querySelector<HTMLButtonElement>('button[aria-label="Entire source root (/)"]')?.click();
    });
    await act(async () => {
      Array.from(container.querySelectorAll('button')).find((button) => button.textContent?.includes('Save Changes'))?.click();
    });

    expect(container.textContent).toContain(i18n.t('fileBrowser.errors.selectOne'));
    expect(vi.mocked(apiJson).mock.calls.some(([url]) => String(url).includes('/scope'))).toBe(false);
  });

  it('shows only directories in the target destination picker', async () => {
    vi.mocked(apiJson).mockImplementation((url) => {
      if (String(url).includes('/browse?role=target')) {
        return Promise.resolve(jsonResponse({
          success: true,
          items: [
            { name: 'Documents', path: '/Documents', is_dir: true, size: 0 },
            { name: 'report.pdf', path: '/report.pdf', is_dir: false, size: 1024 },
          ],
        }));
      }
      if (String(url).includes('/browse')) {
        return Promise.resolve(jsonResponse({ success: true, items: [] }));
      }
      return Promise.resolve(jsonResponse({ success: true }));
    });

    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);

    await act(async () => {
      root.render(<EditSyncModal job={job} onClose={vi.fn()} onSuccess={vi.fn()} />);
      await new Promise((resolve) => setTimeout(resolve, 0));
    });

    const selectFolder = Array.from(container.querySelectorAll('button')).find((button) => button.textContent?.includes('Select folder'));
    expect(selectFolder).toBeDefined();
    await act(async () => {
      selectFolder?.click();
      await new Promise((resolve) => setTimeout(resolve, 0));
    });

    expect(container.textContent).toContain('Documents');
    expect(container.textContent).not.toContain('report.pdf');
  });
});

describe('EditSyncModal source tree and target picker', () => {
  let container: HTMLDivElement;
  let root: Root;
  const file = (path: string, isDir: boolean) => ({ name: path.split('/').pop(), path, is_dir: isDir, size: 1 });
  const listings: Record<string, unknown[]> = {
    '/': [file('/notes.txt', false), file('/Projects', true), file('/Archive', true)],
    '/Projects': [file('/Projects/a.txt', false), file('/Projects/b.txt', false)],
  };

  const settle = () => act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0));
    await new Promise((resolve) => requestAnimationFrame(resolve));
  });
  const row = (name: string, scope: ParentNode = container) => Array.from(scope.querySelectorAll<HTMLElement>('[role="treeitem"]'))
    .find((item) => item.textContent?.includes(name)) as HTMLElement;
  const isSelected = (name: string) => row(name).getAttribute('aria-selected');
  const click = async (label: string, scope: ParentNode = container) => {
    const target = scope.querySelector<HTMLButtonElement>(`button[aria-label="${label}"]`)
      ?? Array.from(scope.querySelectorAll('button')).find((button) => button.textContent?.trim() === label);
    expect(target, label).toBeDefined();
    act(() => target?.click());
    await settle();
  };
  const press = async (key: string) => {
    act(() => {
      document.activeElement?.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true }));
    });
    await settle();
  };
  const savedPaths = async () => {
    await click('Save Changes');
    const call = vi.mocked(apiJson).mock.calls.find(([url]) => String(url).includes('/scope'));
    return JSON.parse(String(call?.[1]?.body)).selected_paths;
  };
  const open = async (selectedPaths: string[]) => {
    act(() => root.render(<EditSyncModal job={{ ...job, selected_paths: selectedPaths }} onClose={vi.fn()} onSuccess={vi.fn()} />));
    await settle();
  };

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    vi.mocked(apiJson).mockReset();
    vi.mocked(apiJson).mockImplementation((url) => {
      const { pathname, searchParams } = new URL(String(url), 'https://api.example.test');
      if (pathname.endsWith('/browse')) {
        return Promise.resolve(jsonResponse({ success: true, items: listings[searchParams.get('path') ?? '/'] ?? [] }));
      }
      return Promise.resolve(jsonResponse({ success: true }));
    });
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
  });

  it('shows the children of a selected folder as selected and saves only the folder', async () => {
    await open(['/Projects', '/Projects/a.txt']);
    await click('Expand Projects');
    expect(isSelected('Projects')).toBe('true');
    expect(isSelected('a.txt')).toBe('true');
    expect(isSelected('b.txt')).toBe('true');
    expect(isSelected('Archive')).toBe('false');
    expect(await savedPaths()).toEqual(['/Projects']);
  });

  it('excludes a single child of a selected folder', async () => {
    await open(['/Projects']);
    await click('Expand Projects');
    await click('Select a.txt');
    expect(isSelected('Projects')).toBe('false');
    expect(await savedPaths()).toEqual(['/Projects/b.txt']);
  });

  it('shows all entries of a whole-root selection as selected and lets one be excluded', async () => {
    await open([]);
    expect(isSelected('Archive')).toBe('true');
    expect(isSelected('notes.txt')).toBe('true');
    await click('Select Archive');
    expect(container.querySelector('button[aria-label="Entire source root (/)"]')?.getAttribute('aria-pressed')).toBe('false');
    expect(await savedPaths()).toEqual(['/Projects', '/notes.txt']);
  });

  it('selects the whole root again when the excluded entry is selected again', async () => {
    await open([]);
    await click('Select Archive');
    await click('Select Archive');
    expect(container.querySelector('button[aria-label="Entire source root (/)"]')?.getAttribute('aria-pressed')).toBe('true');
    expect(await savedPaths()).toEqual([]);
  });

  it('keeps a saved list of all root entries as a list when nothing is changed', async () => {
    await open(['/Archive', '/Projects', '/notes.txt']);
    expect(await savedPaths()).toEqual(['/Archive', '/Projects', '/notes.txt']);
  });

  it('keeps a whole-root selection after browsing and refreshing', async () => {
    await open([]);
    await click('Expand Projects');
    await click('Refresh');
    expect(await savedPaths()).toEqual([]);
  });

  it('supports the keyboard in the source tree', async () => {
    await open(['/Archive']);
    expect(container.querySelector('[role="tree"]')).not.toBeNull();
    expect(container.querySelectorAll('[role="treeitem"][tabindex="0"]')).toHaveLength(1);

    act(() => row('Archive').focus());
    await press('ArrowDown');
    expect(document.activeElement).toBe(row('Projects'));
    await press('ArrowRight');
    expect(row('Projects').getAttribute('aria-expanded')).toBe('true');
    await press('ArrowRight');
    expect(document.activeElement).toBe(row('a.txt'));
    expect(row('a.txt').getAttribute('aria-level')).toBe('2');
    await press(' ');
    expect(isSelected('a.txt')).toBe('true');
    await press('ArrowLeft');
    expect(document.activeElement).toBe(row('Projects'));
    await press('ArrowLeft');
    expect(row('Projects').getAttribute('aria-expanded')).toBe('false');
    await press('End');
    expect(document.activeElement).toBe(row('notes.txt'));
    await press('ArrowDown');
    expect(document.activeElement).toBe(row('notes.txt'));
    await press('Home');
    expect(document.activeElement).toBe(row('Archive'));
  });

  const pickerDialog = () => Array.from(container.querySelectorAll<HTMLElement>('[role="dialog"]')).at(-1) as HTMLElement;

  it('shows new subfolders in the target picker after a refresh', async () => {
    await open([]);
    await click('Select folder');
    await click('Expand Projects', pickerDialog());
    expect(row('2027', pickerDialog())).toBeUndefined();
    listings['/Projects'].push(file('/Projects/2027', true));
    try {
      await click('Refresh', pickerDialog());
      await click('Expand Projects', pickerDialog());
      expect(row('2027', pickerDialog())).toBeDefined();
    } finally {
      listings['/Projects'].pop();
    }
  });

  it.each([
    ['the picker is closed', () => click('Close', pickerDialog()), '/'],
    ['the form is cancelled', () => click('Cancel', pickerDialog()), '/'],
    ['another folder is selected', () => click('Archive', pickerDialog()), '/Archive'],
  ])('does not select a new target folder if %s before it is created', async (_name, moveAway, expected) => {
    const browse = vi.mocked(apiJson).getMockImplementation();
    let finish = () => {};
    vi.mocked(apiJson).mockImplementation((url, ...rest) => String(url).endsWith('/mkdir')
      ? new Promise((resolve) => { finish = () => resolve(jsonResponse({ success: true })); })
      : browse!(url, ...rest));
    await open([]);
    await click('Select folder');
    await click('New folder', pickerDialog());
    const input = pickerDialog().querySelector('input') as HTMLInputElement;
    act(() => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set?.call(input, 'New');
      input.dispatchEvent(new Event('input', { bubbles: true }));
    });
    await click('Create', pickerDialog());
    await moveAway();
    finish();
    await settle();

    await click('Save Changes');
    const call = vi.mocked(apiJson).mock.calls.find(([url]) => String(url).includes('/scope'));
    expect(JSON.parse(String(call?.[1]?.body)).target_dir).toBe(expected);
  });

  it('creates a target folder in the folder selected by keyboard and selects it', async () => {
    await open([]);
    await click('Select folder');
    const picker = Array.from(container.querySelectorAll<HTMLElement>('[role="dialog"]')).at(-1) as HTMLElement;
    act(() => row('Projects', picker).focus());
    await press('Enter');
    await click('New folder', picker);
    const input = picker.querySelector('input') as HTMLInputElement;
    act(() => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set?.call(input, '../New');
      input.dispatchEvent(new Event('input', { bubbles: true }));
    });
    listings['/Projects'].push(file('/Projects/New', true));
    await click('Create', picker);

    const call = vi.mocked(apiJson).mock.calls.find(([url]) => String(url).endsWith('/mkdir'));
    expect(JSON.parse(String(call?.[1]?.body))).toEqual({ role: 'target', path: '/Projects', name: 'New' });
    listings['/Projects'].pop();
    expect(picker.querySelectorAll('[role="treeitem"][aria-selected="true"]')).toHaveLength(1);
    expect(picker.querySelector('[role="treeitem"][aria-selected="true"]')?.textContent).toContain('New');
  });
});
