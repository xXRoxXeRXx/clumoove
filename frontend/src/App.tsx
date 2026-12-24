import { useState, useEffect, useRef, useCallback, lazy, Suspense } from 'react';
import { Avatar } from '@astryxdesign/core/Avatar';
import { Banner } from '@astryxdesign/core/Banner';
import { Card } from '@astryxdesign/core/Card';
import { AuthForm } from './components/AuthForm';
import { Button } from './components/Button';
import { MigrationsDashboard } from './components/MigrationsDashboard';
import type { SettingsTab } from './components/SettingsPage';
import { LanguageSwitcher } from './components/LanguageSwitcher';
import { LoadingIndicator } from './components/LoadingIndicator';
import { ErrorBoundary } from './components/ErrorBoundary';
import { ThemeProvider } from './contexts/ThemeContext';
import { ConfirmationProvider } from './contexts/ConfirmationContext';
import { ToastProvider } from './contexts/ToastContext';
import { useDismissConfirm } from './contexts/useConfirm';
import { useTranslation } from 'react-i18next';
import { logger } from './utils/logger';
import { configuredApiOrigin } from './utils/runtimeConfig';
import { readOneTimeToken, useAppHistory } from './hooks/useAppHistory';
import { useSession } from './hooks/useSession';
import type { MigrationConfig, CloudFile } from './types';
import { safeAvatarUrl } from './utils/avatar';
import { associateUnlinkedFormLabels } from './utils/formLabels';
import { getPublicSettings } from './api/settings';

function parseSettingsTab(tab: string): SettingsTab {
  if (tab === 'connections' || tab === 'appearance' || tab === 'notifications' || tab === 'about') {
    return tab;
  }
  return 'account';
}

// Everything except the sign-in screen and the home dashboard loads on demand so the first
// paint ships a fraction of the app. Likely next screens are prefetched when the browser is idle.
const loadConnectForm = () => import('./components/ConnectForm').then((m) => ({ default: m.ConnectForm }));
const loadFileBrowser = () => import('./components/FileBrowser').then((m) => ({ default: m.FileBrowser }));
const loadDashboard = () => import('./components/Dashboard').then((m) => ({ default: m.Dashboard }));
const loadSyncDashboard = () => import('./components/SyncDashboard').then((m) => ({ default: m.SyncDashboard }));
const loadBackupDashboard = () => import('./components/BackupDashboard').then((m) => ({ default: m.BackupDashboard }));
const loadSettingsPage = () => import('./components/SettingsPage').then((m) => ({ default: m.SettingsPage }));

const ConnectForm = lazy(loadConnectForm);
const FileBrowser = lazy(loadFileBrowser);
const Dashboard = lazy(loadDashboard);
const SyncDashboard = lazy(loadSyncDashboard);
const BackupDashboard = lazy(loadBackupDashboard);
const SettingsPage = lazy(loadSettingsPage);
const AdminPanel = lazy(() => import('./components/AdminPanel').then((m) => ({ default: m.AdminPanel })));
const ResetPasswordForm = lazy(() => import('./components/ResetPasswordForm').then((m) => ({ default: m.ResetPasswordForm })));
const ConfirmEmailChangeForm = lazy(() => import('./components/ConfirmEmailChangeForm').then((m) => ({ default: m.ConfirmEmailChangeForm })));
const FileManager = lazy(() => import('./components/FileManager/FileManager').then((m) => ({ default: m.FileManager })));

function prefetchLikelyScreens(): void {
  void loadConnectForm();
  void loadFileBrowser();
  void loadDashboard();
  void loadSyncDashboard();
  void loadBackupDashboard();
  void loadSettingsPage();
}

function getApiUrl(): string {
  // Production nginx injects a validated runtime origin before this bundle
  // loads. VITE_API_URL remains a development/build-time fallback.
  const configuredOrigin = configuredApiOrigin();
  if (configuredOrigin) return configuredOrigin;
  // Fallback: Dynamically determine the backend API URL.
  // If running behind Nginx or on a non-dev port, use same-origin so requests route through the reverse proxy.
  const protocol = window.location.protocol;
  const hostname = window.location.hostname;
  const port = window.location.port;

  // In standalone local development (e.g. running Vite dev on port 3000 directly without reverse proxy),
  // connect directly to backend API on port 8001.
  if ((hostname === 'localhost' || hostname === '127.0.0.1') && port === '3000') {
    return `${protocol}//${hostname}:8001`;
  }
  // Otherwise, use same origin (e.g. production Nginx, Umbrel app_proxy, custom domain).
  return window.location.origin;
}

const API_URL = getApiUrl();

// Security: warn when the API is reached over plaintext HTTP on a non-loopback
// host, since access tokens and connection credentials would then transit in clear (A04).
if (API_URL.startsWith('http://') && !['localhost', '127.0.0.1'].includes(new URL(API_URL).hostname)) {
  logger.warn('[security] API communication is over plaintext HTTP. Use HTTPS to protect tokens and credentials.');
}

function App() {
  const { t } = useTranslation();
  const dismissConfirm = useDismissConfirm();
  const mainRef = useRef<HTMLElement>(null);
  useEffect(() => {
    const main = mainRef.current;
    if (!main) return;

    associateUnlinkedFormLabels(main);
    const pendingRoots = new Set<ParentNode>();
    let frameId: number | undefined;
    const observer = new MutationObserver((records) => {
      for (const record of records) {
        Array.from(record.addedNodes).forEach((node) => {
          if (node instanceof Element) pendingRoots.add(node.parentElement ?? node);
        });
      }
      if (frameId !== undefined || pendingRoots.size === 0) return;
      frameId = window.requestAnimationFrame(() => {
        pendingRoots.forEach(associateUnlinkedFormLabels);
        pendingRoots.clear();
        frameId = undefined;
      });
    });
    observer.observe(main, { childList: true, subtree: true });
    return () => {
      observer.disconnect();
      if (frameId !== undefined) window.cancelAnimationFrame(frameId);
    };
  }, []);
  // Read once: useAppHistory strips both tokens from the address bar on mount.
  const [resetToken, setResetToken] = useState<string>(() => readOneTimeToken('reset-password'));
  const [emailChangeToken, setEmailChangeToken] = useState<string>(() => readOneTimeToken('confirm-email'));

  const hasStoredSession = localStorage.getItem('has_session') === 'true';
  const [fileStart, setFileStart] = useState<{ profileId: string; path: string } | null>(null);
  const [credentials, setCredentials] = useState<MigrationConfig | null>(null);
  const [initialFiles, setInitialFiles] = useState<CloudFile[]>([]);
  const clearCreationState = useCallback(() => {
    setCredentials(null);
    setInitialFiles([]);
  }, []);
  const {
    step,
    migrationId,
    syncId,
    backupId,
    profileId,
    settingsTab,
    initialMigrationId,
    initialSyncId,
    initialBackupId,
    initialProfileId,
    replaceNav,
    navigate,
    goToOverview,
    goBack,
  } = useAppHistory({
    resetToken,
    emailChangeToken,
    hasStoredSession,
    onLeaveCreationFlow: clearCreationState,
  });
  const [showUserMenu, setShowUserMenu] = useState<boolean>(false);
  const [localStorageEnabled, setLocalStorageEnabled] = useState<boolean>(false);
  const [oauthProviders, setOauthProviders] = useState<Record<string, boolean>>({});
  const userMenuButtonRef = useRef<HTMLButtonElement>(null);

  // Cancel any open confirm when the user leaves the view that opened it.
  useEffect(() => {
    dismissConfirm();
  }, [step, dismissConfirm]);

  const {
    token,
    user,
    isValidating,
    authenticate: handleAuthSuccess,
    logout: handleLogout,
    updateUser: setUser,
  } = useSession({
    apiUrl: API_URL,
    resetToken,
    emailChangeToken,
    initialNavigation: { initialMigrationId, initialSyncId, initialBackupId, initialProfileId },
    replaceNav,
    onLogout: clearCreationState,
  });

  useEffect(() => {
    void getPublicSettings()
      .then((result) => {
        if (!result.ok || !result.data) {
          logger.debug('Settings fetch failed', result);
          return;
        }
        if (result.data.local_storage_enabled === true) {
          setLocalStorageEnabled(true);
        }
        if (result.data.oauth_providers && typeof result.data.oauth_providers === 'object') {
          setOauthProviders(result.data.oauth_providers);
        }
      });
  }, []);
  const userMenuRef = useRef<HTMLDivElement>(null);

  // Once signed in, fetch the likely next screens while the browser is idle.
  const signedIn = Boolean(token && user);
  useEffect(() => {
    if (!signedIn) return;
    if (typeof window.requestIdleCallback === 'function') {
      const handle = window.requestIdleCallback(prefetchLikelyScreens, { timeout: 4000 });
      return () => window.cancelIdleCallback(handle);
    }
    const timer = window.setTimeout(prefetchLikelyScreens, 1500);
    return () => window.clearTimeout(timer);
  }, [signedIn]);

  // Click outside / Escape to close user menu
  useEffect(() => {
    if (!showUserMenu) return;
    userMenuRef.current?.querySelector<HTMLButtonElement>('[role="menuitem"]')?.focus();
    const handleOutsideClick = (e: MouseEvent) => {
      if (userMenuRef.current && !userMenuRef.current.contains(e.target as Node)) {
        setShowUserMenu(false);
        userMenuButtonRef.current?.focus();
      }
    };
    const handleKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        setShowUserMenu(false);
        userMenuButtonRef.current?.focus();
      }
    };
    document.addEventListener('mousedown', handleOutsideClick);
    document.addEventListener('keydown', handleKey);
    return () => {
      document.removeEventListener('mousedown', handleOutsideClick);
      document.removeEventListener('keydown', handleKey);
    };
  }, [showUserMenu]);

  const handleConnectSuccess = (config: MigrationConfig, files: CloudFile[]) => {
    setCredentials(config);
    setInitialFiles(files);
    navigate('select');
  };

  const handleStartSuccess = (id: string, isSync?: boolean, isBackup?: boolean) => {
    // Secrets (source/target passwords, OAuth tokens, SFTP keys) are no longer
    // needed once the migration is created — drop them from memory.
    clearCreationState();
    if (isBackup) {
      navigate('backupdetail', id);
    } else if (isSync) {
      navigate('syncdetail', id);
    } else {
      navigate('dashboard', id);
    }
  };

  const handleResetPasswordSuccess = () => {
    setResetToken('');
    replaceNav('login', '');
  };

  const handleConfirmEmailChangeSuccess = () => {
    // Return to login (refresh tokens were invalidated)
    // Clear the token only afterwards: the form is mounted until then and would resubmit an empty one.
    void handleLogout().then(() => setEmailChangeToken(''));
  };

  const handleReset = () => {
    clearCreationState();
    goToOverview();
  };

  const openFileManagerAtPath = useCallback((nextProfileId: string, path: string) => {
    setFileStart({ profileId: nextProfileId, path });
    navigate('files', nextProfileId);
  }, [navigate]);

  const openFileManagerRoot = useCallback((nextProfileId = '') => {
    setFileStart(null);
    navigate('files', nextProfileId);
  }, [navigate]);

  const handleBack = () => {
    clearCreationState();
    goBack();
  };

  if (isValidating) {
    return (
      <div className="min-h-screen bg-[var(--color-background-body)] text-[var(--color-text-primary)] flex items-center justify-center px-4">
        <Card width={384} padding={6} elevation="low">
          <div className="text-center space-y-2">
            <h1 className="text-lg font-semibold">Clumoove</h1>
            <p className="text-sm text-[var(--color-text-secondary)]">{t('common.initializing')}</p>
          </div>
        </Card>
      </div>
    );
  }

  const userAvatar = safeAvatarUrl(user?.avatar);

  return (
    <div className="min-h-screen bg-[var(--color-background-body)] text-[var(--color-text-primary)] flex flex-col font-sans relative">
      <a
        href="#main-content"
        className="ui-skip-link"
        onClick={(event) => {
          event.preventDefault();
          mainRef.current?.focus();
        }}
      >
        {t('common.skipToContent')}
      </a>

      <header className="sticky top-0 z-[var(--layer-sticky)] border-b border-[var(--color-border)] bg-[var(--color-background-surface)]">
          <div className="mx-auto flex h-16 max-w-6xl items-center gap-3 px-4 sm:px-6">
          <div className="min-w-0">
            {step !== 'login' ? (
            <button
              type="button"
              onClick={goToOverview}
              aria-label={t('nav.overview')}
              className="flex items-center gap-2 text-lg font-semibold tracking-tight text-[var(--color-text-primary)]"
            >
              <span aria-hidden="true" className="ui-brand-logo h-8 w-8 bg-[var(--color-text-primary)]" />
              Clumoove
            </button>
            ) : (
              <div className="flex items-center gap-2 text-lg font-semibold tracking-tight text-[var(--color-text-primary)]">
                <span aria-hidden="true" className="ui-brand-logo h-8 w-8 bg-[var(--color-text-primary)]" />
                Clumoove
              </div>
            )}
          </div>

          {/* User Section in Header */}
          {user && (
            <div className="relative ml-auto" ref={userMenuRef}>
              <button
                ref={userMenuButtonRef}
                type="button"
                onClick={() => setShowUserMenu((open) => !open)}
                aria-haspopup="menu"
                aria-expanded={showUserMenu}
                aria-controls="user-menu"
                className="flex items-center gap-2.5 rounded-[var(--radius-element)] px-2 py-1 cursor-pointer text-sm hover:bg-[var(--color-overlay-hover)] transition-colors"
              >
                <span className="min-w-0 max-w-36 truncate font-medium text-[var(--color-text-primary)] sm:max-w-56">{user.display_name}</span>
                <Avatar
                  src={userAvatar ?? undefined}
                  name={user.display_name}
                  size={28}
                  tooltip={false}
                />
              </button>

              {showUserMenu && (
                <div
                  id="user-menu"
                  role="menu"
                  aria-label={user.display_name}
                  onKeyDown={(event) => {
                    const items = Array.from(event.currentTarget.querySelectorAll<HTMLButtonElement>('[role="menuitem"]'));
                    const currentIndex = items.indexOf(document.activeElement as HTMLButtonElement);
                    if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
                      event.preventDefault();
                      const direction = event.key === 'ArrowDown' ? 1 : -1;
                      items[(currentIndex + direction + items.length) % items.length]?.focus();
                    }
                    if (event.key === 'Home' || event.key === 'End') {
                      event.preventDefault();
                      items[event.key === 'Home' ? 0 : items.length - 1]?.focus();
                    }
                  }}
                  className="absolute right-0 top-full z-[var(--layer-menu)] mt-2 w-48 rounded-[var(--radius-container)] border border-[var(--color-border)] bg-[var(--color-background-popover)] p-1 shadow-[var(--shadow-med)]"
                >
                  {user?.role === 'ADMIN' && (
                    <button
                      type="button"
                      role="menuitem"
                      tabIndex={-1}
                      onClick={() => {
                        navigate('admin');
                        setShowUserMenu(false);
                      }}
                      className="w-full rounded-[var(--radius-inner)] px-3 py-2 text-left text-sm text-[var(--color-text-primary)] hover:bg-[var(--color-overlay-hover)]"
                    >
                      {t('nav.admin')}
                    </button>
                  )}
                  <button
                    type="button"
                    role="menuitem"
                    tabIndex={-1}
                    onClick={() => {
                      navigate('settings');
                      setShowUserMenu(false);
                    }}
                    className="w-full rounded-[var(--radius-inner)] px-3 py-2 text-left text-sm text-[var(--color-text-primary)] hover:bg-[var(--color-overlay-hover)]"
                  >
                    {t('nav.settings')}
                  </button>
                  <button
                    type="button"
                    role="menuitem"
                    tabIndex={-1}
                    onClick={() => {
                      void handleLogout();
                      setShowUserMenu(false);
                    }}
                    className="w-full rounded-[var(--radius-inner)] px-3 py-2 text-left text-sm text-[var(--color-text-error)] hover:bg-[var(--color-error-muted)]"
                  >
                    {t('nav.logout')}
                  </button>
                </div>
              )}
            </div>
          )}
        </div>
      </header>

      <main ref={mainRef} id="main-content" tabIndex={-1} className={`focus:outline-none mx-auto flex w-full max-w-6xl flex-grow flex-col px-4 py-6 sm:px-6 sm:py-8 ${step === 'login' || step === 'reset-password' || step === 'confirm-email' ? 'justify-center' : 'justify-start'}`}>
        <div key={`${step}:${migrationId}:${syncId}:${backupId}:${profileId}`} className="ui-view-enter w-full">
          {signedIn && user?.totp_setup_required && (
            <div role="status" className="mb-6">
              <Banner
                status="warning"
                title={t('auth.totpSetupRequired')}
                endContent={step === 'settings' ? undefined : (
                  <Button variant="secondary" onClick={() => navigate('settings', 'account')}>
                    {t('auth.totpOpenSettings')}
                  </Button>
                )}
              />
            </div>
          )}
          <Suspense
            fallback={(
              <div className="flex min-h-[50vh] items-center justify-center p-8">
                <LoadingIndicator label={t('common.loading')} />
              </div>
            )}
          >
          {step === 'login' && (
            <AuthForm onAuthSuccess={handleAuthSuccess} />
          )}

          {step === 'reset-password' && (
            <ResetPasswordForm
              token={resetToken}
              onSuccess={handleResetPasswordSuccess}
            />
          )}

          {step === 'confirm-email' && (
            <ConfirmEmailChangeForm
              token={emailChangeToken}
              onSuccess={handleConfirmEmailChangeSuccess}
            />
          )}

          {step === 'history' && (
            <MigrationsDashboard
              apiUrl={API_URL}
              token={token}
              user={user}
              onStartNewMigration={() => navigate('connect')}
              onSelectActiveMigration={(id) => {
                navigate('dashboard', id);
              }}
              onSelectActiveSync={(id) => {
                navigate('syncdetail', id);
              }}
              onSelectActiveBackup={(id) => {
                navigate('backupdetail', id);
              }}
              onOpenFileManager={openFileManagerAtPath}
              onOpenFilemanagerRoot={() => openFileManagerRoot(profileId)}
            />
          )}

          {step === 'files' && (
            <>
              <FileManager
                profileId={profileId}
                initialPath={fileStart?.profileId === profileId ? fileStart.path : undefined}
                onProfileChange={openFileManagerRoot}
                onOpenManager={() => navigate('settings', 'connections')}
                onBack={handleBack}
              />
            </>
          )}

          {step === 'syncdetail' && (
            <ErrorBoundary
              scope="transfer"
              fallback={() => (
                <TransferErrorFallback onBack={handleBack} />
              )}
            >
              <SyncDashboard
                syncId={syncId}
                apiUrl={API_URL}
                onBack={handleBack}
              />
            </ErrorBoundary>
          )}

          {step === 'backupdetail' && (
            <ErrorBoundary
              scope="transfer"
              fallback={() => (
                <TransferErrorFallback onBack={handleBack} />
              )}
            >
              <BackupDashboard
                backupId={backupId}
                onBack={handleBack}
              />
            </ErrorBoundary>
          )}

          {step === 'connect' && (
            <ConnectForm 
              onConnectSuccess={handleConnectSuccess} 
              apiUrl={API_URL} 
              localStorageEnabled={localStorageEnabled}
              oauthProviders={oauthProviders}
              onBack={handleBack}
            />
          )}
          
          {step === 'select' && credentials && (
            <FileBrowser
              initialFiles={initialFiles}
              credentials={credentials}
              onBack={handleBack}
              onStartSuccess={handleStartSuccess}
            />
          )}
          
          {step === 'dashboard' && (
            <ErrorBoundary
              scope="transfer"
              fallback={() => (
                <TransferErrorFallback onReset={handleReset} />
              )}
            >
              <Dashboard
                migrationId={migrationId}
                apiUrl={API_URL}
                onReset={handleReset}
              />
            </ErrorBoundary>
          )}

          {step === 'settings' && (
            <SettingsPage
              key={`${user?.id}:${settingsTab || 'account'}`}
              apiUrl={API_URL}
              user={user}
              onBack={handleBack}
              onUpdateUser={(updated) => setUser(updated)}
              oauthProviders={oauthProviders}
              localStorageEnabled={localStorageEnabled}
              initialTab={parseSettingsTab(settingsTab)}
            />
          )}

          {step === 'admin' && user?.role === 'ADMIN' && (
            <AdminPanel
              user={user}
              onBack={handleBack}
            />
          )}
          </Suspense>
        </div>
      </main>

      {/* Footer */}
      <footer className="mt-auto border-t border-[var(--color-border)] bg-[var(--color-background-surface)] py-4">
        <div className="mx-auto flex max-w-6xl items-center justify-end px-4 sm:px-6">
          <LanguageSwitcher authenticated={Boolean(user && token)} />
        </div>
      </footer>
    </div>
  );
}

// Wrap App with ThemeProvider, ConfirmationProvider, ToastProvider
function AppWithTheme() {
  return (
    <ThemeProvider>
      <ConfirmationProvider>
        <ToastProvider>
          <App />
        </ToastProvider>
      </ConfirmationProvider>
    </ThemeProvider>
  );
}

export default AppWithTheme;

type TransferErrorFallbackProps = {
  onReset?: () => void;
  onBack?: () => void;
};

function TransferErrorFallback({ onReset, onBack }: TransferErrorFallbackProps) {
  const { t } = useTranslation();
  return (
    <main className="flex min-h-screen items-center justify-center bg-[var(--color-background-body)] p-6 text-[var(--color-text-primary)]">
      <Card maxWidth={448} padding={6} elevation="low">
        <section className="space-y-4 text-center" role="alert" aria-live="assertive">
          <h1 className="text-xl font-semibold">{t('errorBoundary.transferTitle')}</h1>
          <p className="text-[var(--color-text-secondary)]">{t('errorBoundary.transferDescription')}</p>
          <div className="flex justify-center gap-3">
            <Button variant="primary" onClick={() => window.location.reload()}>
              {t('errorBoundary.reload')}
            </Button>
            {(onReset || onBack) && (
              <Button variant="secondary" onClick={() => (onReset ?? onBack)?.()}>
                {t('errorBoundary.backToOverview')}
              </Button>
            )}
          </div>
        </section>
      </Card>
    </main>
  );
}
