import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '../../i18n';
import { ProviderSelector } from './ProviderSelector';
import { buildProviderOptions } from './providerOptions';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

describe('ProviderSelector', () => {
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

  it('renders separate Storage and Mail blocks and allows selecting IMAP', () => {
    const onSelect = vi.fn();

    act(() => {
      root.render(
        <ProviderSelector
          providers={buildProviderOptions()}
          selectedProvider="nextcloud"
          onSelectProvider={onSelect}
          label="Provider"
        />,
      );
    });

    expect(container.textContent).toContain('Storage');
    expect(container.textContent).toContain('Mail');

    const buttons = Array.from(container.querySelectorAll<HTMLButtonElement>('button[role="radio"]'));
    const imapButton = buttons.find((b) => b.textContent?.includes('IMAP'));
    expect(imapButton).toBeDefined();

    act(() => {
      imapButton!.click();
    });
    expect(onSelect).toHaveBeenCalledWith('imap');
  });
});
