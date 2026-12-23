// @vitest-environment jsdom
import { act } from 'react';
import { createRoot } from 'react-dom/client';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ThemeProvider } from '../contexts/ThemeContext';
import { ErrorBoundary } from './ErrorBoundary';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function Bomb({ armed }: { armed: boolean }) {
  if (armed) throw new Error('boom');
  return null;
}

describe('ErrorBoundary', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    localStorage.clear();
  });

  it.each(['light', 'dark'])('keeps the %s theme on <html> when ThemeProvider crashes away', (theme) => {
    vi.spyOn(console, 'error').mockImplementation(() => undefined);
    localStorage.setItem('clumoove-theme-preference', theme);
    const container = document.createElement('div');
    const root = createRoot(container);
    const tree = (armed: boolean) => (
      <ErrorBoundary>
        <ThemeProvider><Bomb armed={armed} /></ThemeProvider>
      </ErrorBoundary>
    );

    act(() => root.render(tree(false)));
    act(() => root.render(tree(true)));

    expect(container.querySelector('[role="alert"]')).not.toBeNull();
    expect(document.documentElement.getAttribute('data-theme')).toBe(theme);
    act(() => root.unmount());
  });
});
