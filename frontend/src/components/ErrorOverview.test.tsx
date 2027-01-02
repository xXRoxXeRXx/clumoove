import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../i18n';
import { listErrors, type ErrorListItem } from '../api/errors';
import { ErrorOverview } from './ErrorOverview';

vi.mock('../api/errors', () => ({ listErrors: vi.fn() }));

const item = (extra: Partial<ErrorListItem>): ErrorListItem => ({
  id: '1', kind: 'transfer', resource_type: 'files', path: '/a.txt', status: 'FAILED', attempts: 1,
  error_message: 'disk error', occurred_at: '2026-01-01T00:00:00Z', ...extra,
});

describe('ErrorOverview', () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await i18n.changeLanguage('en');
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
  });

  it('translates stored codes and names failed messages by folder and subject', async () => {
    vi.mocked(listErrors).mockResolvedValue({
      ok: true,
      status: 200,
      data: {
        total: 2,
        errors: [
          item({
            id: '2', resource_type: 'mails', path: '/INBOX/1:42', error_message: 'IMAP_MESSAGE_TOO_LARGE',
            metadata: { custom_props: { imap_folder: '/INBOX', mail_subject: 'Holiday video' } },
          }),
          item({}),
        ],
      },
    } as Awaited<ReturnType<typeof listErrors>>);
    await act(async () => {
      root.render(<ErrorOverview endpoint="/api/migration/1/errors" refreshKey={1} />);
    });

    expect(container.textContent).toContain('Holiday video');
    expect(container.textContent).not.toContain('1:42');
    expect(container.textContent).toContain('The message is larger than the target mail server allows.');
    expect(container.textContent).toContain('/a.txt');
    expect(container.textContent).toContain('disk error');
  });
});
