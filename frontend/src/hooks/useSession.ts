import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import type { User } from '../types';
import { configureApiClient, endSession, refreshAccessToken } from '../utils/apiClient';
import { getCurrentUser, getSessionTarget } from '../api/auth';
import { logger } from '../utils/logger';
import { clearThumbnailCaches } from '../utils/thumbnailLoader';
import type { AppStep } from './useAppHistory';

type SessionNavigation = {
  initialMigrationId?: string;
  initialSyncId?: string;
  initialBackupId?: string;
  initialProfileId?: string;
};

type UseSessionOptions = {
  apiUrl: string;
  resetToken: string | null;
  emailChangeToken: string | null;
  initialNavigation: SessionNavigation;
  replaceNav: (step: AppStep, id?: string) => void;
  onLogout?: () => void;
};

type DeepLinkTarget = { path: string; id: string; step: AppStep };

function deepLinkTarget({ initialMigrationId, initialSyncId, initialBackupId, initialProfileId }: SessionNavigation): DeepLinkTarget | null {
  if (initialMigrationId) return { path: 'migration', id: initialMigrationId, step: 'dashboard' };
  if (initialSyncId) return { path: 'sync', id: initialSyncId, step: 'syncdetail' };
  if (initialBackupId) return { path: 'backup', id: initialBackupId, step: 'backupdetail' };
  if (initialProfileId) return { path: 'profiles', id: initialProfileId, step: 'files' };
  return null;
}

function usePreferredLanguage() {
  const { i18n } = useTranslation();
  return useCallback((user: User) => {
    if (user.language === 'de' || user.language === 'en') {
      localStorage.setItem('i18nextLng', user.language);
      void i18n.changeLanguage(user.language);
    }
  }, [i18n]);
}

export function useSession({
  apiUrl,
  resetToken,
  emailChangeToken,
  initialNavigation,
  replaceNav,
  onLogout,
}: UseSessionOptions) {
  const { initialMigrationId, initialSyncId, initialBackupId, initialProfileId } = initialNavigation;
  const hasStoredSession = localStorage.getItem('has_session') === 'true';
  const [token, setToken] = useState('');
  const tokenRef = useRef('');
  const [user, setUser] = useState<User | null>(null);
  const [isValidating, setIsValidating] = useState(
    () => !resetToken && !emailChangeToken && hasStoredSession,
  );
  const applyPreferredLanguage = usePreferredLanguage();

  // Raw fetch is intentional for logout: it relies on HttpOnly cookie credentials
  // and must not re-enter apiFetch's 401 refresh-and-retry interceptor.
  const logoutPromiseRef = useRef<Promise<void> | null>(null);
  const logout = useCallback((): Promise<void> => {
    // Requests failing while logout runs may ask for it again; run it once.
    logoutPromiseRef.current ??= (async () => {
      try {
        await endSession(async (signal) => {
          await fetch(`${apiUrl}/api/auth/logout`, { method: 'POST', credentials: 'include', signal });
        });
      } catch (error) {
        logger.error('Logout request failed', error);
      }
      localStorage.removeItem('has_session');
      tokenRef.current = '';
      setToken('');
      setUser(null);
      clearThumbnailCaches();
      onLogout?.();
      replaceNav('login', '');
    })().finally(() => {
      logoutPromiseRef.current = null;
    });
    return logoutPromiseRef.current;
  }, [apiUrl, onLogout, replaceNav]);

  useEffect(() => {
    configureApiClient({
      apiUrl,
      getAccessToken: () => tokenRef.current,
      setAccessToken: (nextToken) => {
        tokenRef.current = nextToken;
        setToken(nextToken);
      },
      onAuthFailure: () => void logout(),
    });
  }, [apiUrl, logout]);

  useEffect(() => {
    if (resetToken || emailChangeToken || !hasStoredSession) return;
    let cancelled = false;

    const restore = async () => {
      try {
        await refreshAccessToken();
        if (cancelled) return;

        const meResult = await getCurrentUser();
        if (meResult.ok === false) throw new Error('Profile fetch failed');
        const nextUser = meResult.data;
        if (cancelled) return;
        setUser(nextUser);
        applyPreferredLanguage(nextUser);

        const target = deepLinkTarget({ initialMigrationId, initialSyncId, initialBackupId, initialProfileId });
        if (target) {
          const response = await getSessionTarget(target.path as 'migration' | 'sync' | 'backup' | 'profiles', target.id);
          replaceNav(response.ok ? target.step : 'history', response.ok ? target.id : '');
        } else {
          replaceNav('history', '');
        }
      } catch (error) {
        if (!cancelled) {
          logger.error('Silent login error', error);
          localStorage.removeItem('has_session');
          replaceNav('login', '');
        }
      } finally {
        if (!cancelled) setIsValidating(false);
      }
    };

    void restore();
    return () => { cancelled = true; };
  }, [applyPreferredLanguage, emailChangeToken, hasStoredSession, initialBackupId, initialMigrationId, initialProfileId, initialSyncId, replaceNav, resetToken]);

  useEffect(() => {
    if (!token) return;
    let cancelled = false;
    const interval = window.setInterval(async () => {
      try {
        await refreshAccessToken();
      } catch {
        // Once this token is gone, a late failure must not end a newer session.
        if (!cancelled) void logout();
      }
    }, 14 * 60 * 1000);
    return () => {
      cancelled = true;
      window.clearInterval(interval);
    };
  }, [logout, token]);

  const authenticate = useCallback((accessToken: string, loggedUser: User) => {
    localStorage.setItem('has_session', 'true');
    tokenRef.current = accessToken;
    setToken(accessToken);
    setUser(loggedUser);
    applyPreferredLanguage(loggedUser);
    replaceNav('history', '');
  }, [applyPreferredLanguage, replaceNav]);

  return { token, user, isValidating, authenticate, logout, updateUser: setUser };
}
