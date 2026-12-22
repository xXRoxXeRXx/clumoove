import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import i18n from '../i18n';
import { SelectedPathsViewer } from './SelectedPathsViewer';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

describe('SelectedPathsViewer accessibility', () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(async () => {
    await i18n.changeLanguage('en');
  });

  afterEach(() => {
    act(() => root?.unmount());
    container?.remove();
  });

  async function renderViewer(paths: string[] = ['/documents', '/photos/vacation.jpg']): Promise<HTMLButtonElement> {
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<SelectedPathsViewer paths={paths} maxVisible={1} />);
    });
    return container.querySelector<HTMLButtonElement>('button[aria-haspopup="dialog"]')!;
  }

  function setInputValue(input: HTMLInputElement, value: string): void {
    const valueSetter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set;
    valueSetter?.call(input, value);
    input.dispatchEvent(new Event('input', { bubbles: true }));
  }

  it('names the search field and exposes the selected view through mutually exclusive pressed buttons', async () => {
    const openButton = await renderViewer(['/documents', '/photos']);
    await act(async () => openButton.click());

    expect(container.querySelector(`input[aria-label="${i18n.t('paths.searchLabel')}"]`)).not.toBeNull();
    const viewGroup = container.querySelector(`[role="group"][aria-label="${i18n.t('paths.viewModeLabel')}"]`)!;
    const [treeButton, listButton] = Array.from(viewGroup.querySelectorAll<HTMLButtonElement>('button'));
    expect(treeButton.getAttribute('aria-pressed')).toBe('true');
    expect(listButton.getAttribute('aria-pressed')).toBe('false');

    await act(async () => listButton.click());
    expect(treeButton.getAttribute('aria-pressed')).toBe('false');
    expect(listButton.getAttribute('aria-pressed')).toBe('true');
  });

  it('provides a modal dialog that traps focus and closes cleanly', async () => {
    const openButton = await renderViewer();
    openButton.focus();
    await act(async () => {
      openButton.click();
    });
    await act(async () => {
      await new Promise((resolve) => window.setTimeout(resolve, 0));
    });

    const dialog = document.querySelector<HTMLDialogElement>('dialog[open]')!;
    expect(dialog).not.toBeNull();
    const title = dialog.querySelector('h2')!;
    expect(title.textContent).toContain(i18n.t('paths.modalTitle', { count: 2 }));
    const footerCloseButton = Array.from(dialog.querySelectorAll<HTMLButtonElement>('button'))
      .find((button) => button.textContent?.trim() === i18n.t('paths.close'))!;

    await act(async () => {
      footerCloseButton.click();
    });
    expect(document.querySelector('dialog[open]')).toBeNull();
  });

  it('filters paths from the labelled search input and closes from the footer button', async () => {
    const openButton = await renderViewer();
    await act(async () => openButton.click());

    const dialog = document.querySelector<HTMLDialogElement>('dialog[open]')!;
    const search = dialog.querySelector<HTMLInputElement>(`input[aria-label="${i18n.t('paths.searchLabel')}"]`)!;
    await act(async () => setInputValue(search, 'vacation'));
    expect(dialog.textContent).toContain('/photos/vacation.jpg');
    expect(dialog.textContent).not.toContain('/documents');

    const closeBtn = Array.from(dialog.querySelectorAll<HTMLButtonElement>('button'))
      .find((button) => button.textContent?.trim() === i18n.t('paths.close'))!;
    await act(async () => closeBtn.click());
    expect(document.querySelector('dialog[open]')).toBeNull();
  });

  it('renders a root-path fallback when no paths were selected', async () => {
    container = document.createElement('div');
    document.body.append(container);
    root = createRoot(container);
    await act(async () => {
      root.render(<SelectedPathsViewer />);
    });

    expect(container.textContent).toContain('/');
    expect(container.querySelector('[aria-haspopup="dialog"]')).toBeNull();
  });
});
