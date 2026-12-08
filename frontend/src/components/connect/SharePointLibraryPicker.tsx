import { useEffect, useRef, useState, type KeyboardEvent } from 'react';
import { useTranslation } from 'react-i18next';
import {
  ArrowPathIcon as RefreshCw,
  CheckCircleIcon as CheckCircle2,
  ExclamationCircleIcon as AlertCircle,
  FolderOpenIcon,
  MagnifyingGlassIcon,
} from '../icons';
import {
  listSharePointLibraries,
  searchSharePointSites,
  type SharePointLibrary,
  type SharePointSite,
} from '../../api/sharepoint';
import { useApiError } from '../../utils/apiError';
import { isValidSharePointLibraryUrl } from './connectionWorkflow';

const inputCls = 'ui-input w-full px-3 py-2 text-sm font-sans';
const labelCls = 'block text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono mb-2';

export interface SharePointLibraryPickerProps {
  idPrefix: string;
  accessToken: string;
  profileId?: string;
  selectedUrl: string;
  onSelectUrl: (url: string) => void;
}

export function SharePointLibraryPicker({
  idPrefix,
  accessToken,
  profileId,
  selectedUrl,
  onSelectUrl,
}: SharePointLibraryPickerProps) {
  const { t } = useTranslation();
  const translateApiError = useApiError();

  const [query, setQuery] = useState('');
  const [sites, setSites] = useState<SharePointSite[]>([]);
  const [hasSearched, setHasSearched] = useState(false);
  const [searchingSites, setSearchingSites] = useState(false);
  const [sitesError, setSitesError] = useState<string | null>(null);

  const [selectedSite, setSelectedSite] = useState<SharePointSite | null>(null);
  const [libraries, setLibraries] = useState<SharePointLibrary[]>([]);
  const [loadingLibraries, setLoadingLibraries] = useState(false);
  const [librariesError, setLibrariesError] = useState<string | null>(null);
  const [selectedLibraryName, setSelectedLibraryName] = useState('');

  const sitesAbortRef = useRef<AbortController | null>(null);
  const librariesAbortRef = useRef<AbortController | null>(null);

  useEffect(() => () => {
    sitesAbortRef.current?.abort();
    librariesAbortRef.current?.abort();
  }, []);

  const searchInputId = `${idPrefix}-sharepoint-site-search`;
  const hasValidLibrary = isValidSharePointLibraryUrl(selectedUrl);

  const handleSearchSites = async () => {
    sitesAbortRef.current?.abort();
    const controller = new AbortController();
    sitesAbortRef.current = controller;

    setSearchingSites(true);
    setSitesError(null);
    setHasSearched(true);

    try {
      const result = await searchSharePointSites({
        accessToken: accessToken || undefined,
        profileId: accessToken ? undefined : profileId,
        query: query.trim(),
        signal: controller.signal,
      });
      if (controller.signal.aborted) return;

      if (result.ok === false) {
        setSites([]);
        setSitesError(
          result.networkError ? t('connect.errors.networkError') : translateApiError(result.errorCode),
        );
        return;
      }
      if (!result.data?.success) {
        setSites([]);
        setSitesError(translateApiError(result.data?.error_code));
        return;
      }

      setSites(result.data.sites ?? []);
    } finally {
      if (!controller.signal.aborted) {
        setSearchingSites(false);
      }
    }
  };

  const handleSelectSite = async (site: SharePointSite) => {
    librariesAbortRef.current?.abort();
    const controller = new AbortController();
    librariesAbortRef.current = controller;

    setSelectedSite(site);
    setLibraries([]);
    setLibrariesError(null);
    setLoadingLibraries(true);

    try {
      const result = await listSharePointLibraries({
        accessToken: accessToken || undefined,
        profileId: accessToken ? undefined : profileId,
        siteId: site.id,
        signal: controller.signal,
      });
      if (controller.signal.aborted) return;

      if (result.ok === false) {
        setLibraries([]);
        setLibrariesError(
          result.networkError ? t('connect.errors.networkError') : translateApiError(result.errorCode),
        );
        return;
      }
      if (!result.data?.success) {
        setLibraries([]);
        setLibrariesError(translateApiError(result.data?.error_code));
        return;
      }

      setLibraries(result.data.libraries ?? []);
    } finally {
      if (!controller.signal.aborted) {
        setLoadingLibraries(false);
      }
    }
  };

  const handleSelectLibrary = (library: SharePointLibrary) => {
    setSelectedLibraryName(library.name);
    onSelectUrl(library.connection_url);
  };

  const handleSearchKeyDown = (event: KeyboardEvent<HTMLInputElement>) => {
    if (event.key === 'Enter') {
      event.preventDefault();
      void handleSearchSites();
    }
  };

  return (
    <div className="space-y-3 rounded-md border border-[var(--color-border)] bg-[var(--color-bg-tertiary)] p-3.5">
      <div className="space-y-1.5">
        <label htmlFor={searchInputId} className={labelCls}>
          {t('connect.sharepoint.siteSearchLabel')}
        </label>
        <div className="flex gap-2">
          <input
            id={searchInputId}
            type="search"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            onKeyDown={handleSearchKeyDown}
            placeholder={t('connect.sharepoint.siteSearchPlaceholder')}
            className={inputCls}
            autoComplete="off"
          />
          <button
            type="button"
            onClick={() => void handleSearchSites()}
            disabled={searchingSites}
            aria-busy={searchingSites}
            className="ui-button-secondary shrink-0 px-3 py-2 text-[11px] font-mono font-bold flex items-center gap-1.5 disabled:opacity-50 disabled:cursor-not-allowed"
          >
            {searchingSites ? (
              <RefreshCw className="w-3.5 h-3.5 animate-spin" aria-hidden="true" />
            ) : (
              <MagnifyingGlassIcon className="w-3.5 h-3.5" aria-hidden="true" />
            )}
            <span>{t('connect.sharepoint.searchSites')}</span>
          </button>
        </div>
      </div>

      {searchingSites && (
        <p role="status" aria-live="polite" className="text-xs text-[var(--color-text-muted)] font-sans flex items-center gap-1.5">
          <RefreshCw className="w-3.5 h-3.5 animate-spin shrink-0" aria-hidden="true" />
          <span>{t('connect.sharepoint.searchingSites')}</span>
        </p>
      )}

      {sitesError && (
        <div role="alert" className="ui-alert ui-alert-error p-2.5 flex items-start gap-2 text-left">
          <AlertCircle className="w-4 h-4 text-[var(--color-error-text)] shrink-0 mt-0.5" aria-hidden="true" />
          <p className="text-xs font-semibold text-[var(--color-error-text)] leading-normal">{sitesError}</p>
        </div>
      )}

      {!searchingSites && !sitesError && hasSearched && sites.length === 0 && (
        <p role="status" aria-live="polite" className="text-xs text-[var(--color-text-muted)] font-sans">
          {t('connect.sharepoint.noSitesFound')}
        </p>
      )}

      {!searchingSites && sites.length > 0 && (
        <div className="space-y-1.5">
          <p className={labelCls}>{t('connect.sharepoint.sitesHeading')}</p>
          <ul className="space-y-1.5 max-h-40 overflow-y-auto" aria-label={t('connect.sharepoint.sitesHeading')}>
            {sites.map((site) => {
              const isSelected = selectedSite?.id === site.id;
              return (
                <li key={site.id}>
                  <button
                    type="button"
                    aria-pressed={isSelected}
                    onClick={() => void handleSelectSite(site)}
                    className={`w-full text-left px-3 py-2 rounded-md border text-xs transition-colors cursor-pointer ${
                      isSelected
                        ? 'border-[var(--color-bg-inverse)] bg-[var(--color-bg-primary)] text-[var(--color-text-primary)] font-semibold'
                        : 'border-[var(--color-border)] bg-[var(--color-bg-primary)] text-[var(--color-text-secondary)] hover:bg-[var(--color-hover)]'
                    }`}
                  >
                    <span className="block truncate font-sans">{site.display_name || site.name}</span>
                    {site.web_url && (
                      <span className="block truncate text-[10px] font-mono text-[var(--color-text-muted)]">
                        {site.web_url}
                      </span>
                    )}
                  </button>
                </li>
              );
            })}
          </ul>
        </div>
      )}

      {selectedSite && (
        <div className="space-y-1.5 pt-2 border-t border-[var(--color-border-light)]">
          <p className={labelCls}>
            {t('connect.sharepoint.librariesHeading', { site: selectedSite.display_name || selectedSite.name })}
          </p>

          {loadingLibraries && (
            <p role="status" aria-live="polite" className="text-xs text-[var(--color-text-muted)] font-sans flex items-center gap-1.5">
              <RefreshCw className="w-3.5 h-3.5 animate-spin shrink-0" aria-hidden="true" />
              <span>{t('connect.sharepoint.loadingLibraries')}</span>
            </p>
          )}

          {librariesError && (
            <div role="alert" className="ui-alert ui-alert-error p-2.5 flex items-start gap-2 text-left">
              <AlertCircle className="w-4 h-4 text-[var(--color-error-text)] shrink-0 mt-0.5" aria-hidden="true" />
              <p className="text-xs font-semibold text-[var(--color-error-text)] leading-normal">{librariesError}</p>
            </div>
          )}

          {!loadingLibraries && !librariesError && libraries.length === 0 && (
            <p role="status" aria-live="polite" className="text-xs text-[var(--color-text-muted)] font-sans">
              {t('connect.sharepoint.noLibrariesFound')}
            </p>
          )}

          {!loadingLibraries && libraries.length > 0 && (
            <ul className="space-y-1.5 max-h-40 overflow-y-auto" aria-label={t('connect.sharepoint.librariesListLabel')}>
              {libraries.map((library) => {
                const isSelected = selectedUrl === library.connection_url;
                return (
                  <li key={library.id}>
                    <button
                      type="button"
                      aria-pressed={isSelected}
                      onClick={() => handleSelectLibrary(library)}
                      className={`w-full text-left px-3 py-2 rounded-md border text-xs transition-colors cursor-pointer flex items-center gap-2 ${
                        isSelected
                          ? 'border-[var(--color-success-border)] bg-[var(--color-success-bg)] text-[var(--color-success-text)] font-semibold'
                          : 'border-[var(--color-border)] bg-[var(--color-bg-primary)] text-[var(--color-text-secondary)] hover:bg-[var(--color-hover)]'
                      }`}
                    >
                      <FolderOpenIcon className="w-4 h-4 shrink-0" aria-hidden="true" />
                      <span className="min-w-0 flex-1">
                        <span className="block truncate font-sans">{library.name}</span>
                        {library.web_url && (
                          <span className="block truncate text-[10px] font-mono opacity-80">
                            {library.web_url}
                          </span>
                        )}
                      </span>
                      {isSelected && <CheckCircle2 className="w-4 h-4 shrink-0" aria-hidden="true" />}
                    </button>
                  </li>
                );
              })}
            </ul>
          )}
        </div>
      )}

      {hasValidLibrary && (
        <div className="border border-[var(--color-success-border)] bg-[var(--color-success-bg)] px-3 py-2 rounded-md text-[var(--color-success-text)] flex items-center gap-2">
          <CheckCircle2 className="w-4 h-4 shrink-0" aria-hidden="true" />
          <div className="min-w-0">
            <p className="text-[10px] font-mono font-bold uppercase tracking-wider">
              {t('connect.sharepoint.selectedLibrary')}
            </p>
            <p className="text-xs font-sans truncate">
              {selectedLibraryName || selectedUrl}
            </p>
          </div>
        </div>
      )}
    </div>
  );
}
