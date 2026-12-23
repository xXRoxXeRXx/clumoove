import { Component, type ErrorInfo, type ReactNode } from 'react';
import { Card } from '@astryxdesign/core/Card';
import { Theme } from '@astryxdesign/core/theme';
import { neutralTheme } from '@astryxdesign/theme-neutral/built';
import i18n from '../i18n';
import { useTheme } from '../hooks/useTheme';
import { markBoundaryError } from '../utils/boundaryErrors';
import { logger } from '../utils/logger';
import { Button } from './Button';

type ErrorBoundaryProps = {
  children: ReactNode;
  /** Logical area the boundary guards, e.g. "dashboard" or "transfer". */
  scope?: string;
  /** Optional inline fallback render. Defaults to a full-page recovery view. */
  fallback?: () => ReactNode;
};

type ErrorBoundaryState = { failed: boolean };

/** The root boundary sits outside ThemeProvider, whose unmount clears the theme from <html>. */
function FallbackTheme({ children }: { children: ReactNode }) {
  const { effectiveTheme } = useTheme();
  return <Theme theme={neutralTheme} mode={effectiveTheme}>{children}</Theme>;
}

export class ErrorBoundary extends Component<ErrorBoundaryProps, ErrorBoundaryState> {
  state: ErrorBoundaryState = { failed: false };

  private reset = (): void => {
    this.setState({ failed: false });
  };

  static getDerivedStateFromError(): ErrorBoundaryState {
    return { failed: true };
  }

  componentDidCatch(error: Error, info: ErrorInfo): void {
    markBoundaryError(error);
    logger.error('application render failed', error, {
      route: window.location.pathname,
      scope: this.props.scope,
      componentStack: info.componentStack,
    });
  }

  render(): ReactNode {
    if (!this.state.failed) return this.props.children;
    if (this.props.fallback) return this.props.fallback();

    return (
      <FallbackTheme>
        <main className="flex min-h-screen items-center justify-center bg-[var(--color-background-body)] p-6 text-[var(--color-text-primary)]">
          <Card maxWidth={448} padding={6} elevation="low">
            <section className="space-y-4 text-center" role="alert" aria-live="assertive">
              <h1 className="text-xl font-semibold">{i18n.t('errorBoundary.title')}</h1>
              <p className="text-[var(--color-text-secondary)]">{i18n.t('errorBoundary.description')}</p>
              <div className="flex justify-center gap-3">
                <Button variant="secondary" onClick={this.reset}>
                  {i18n.t('common.retry')}
                </Button>
                <Button variant="primary" onClick={() => window.location.reload()}>
                  {i18n.t('errorBoundary.reload')}
                </Button>
              </div>
            </section>
          </Card>
        </main>
      </FallbackTheme>
    );
  }
}
