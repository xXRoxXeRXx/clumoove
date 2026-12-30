import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import type { CloudFile } from '../../types';
import { apiErrorMessage, type ApiJsonResult } from '../../utils/apiClient';
import { useApiError } from '../../utils/apiError';
import { logger } from '../../utils/logger';
import { sortEntries, type DirectoryResponse } from './directorySource';

interface DirectoryTreeOptions {
  browse: (path: string, signal: AbortSignal) => Promise<ApiJsonResult<DirectoryResponse>>;
  /** Translation key of the message for failures without an error code. */
  errorKey: string;
  onError: (message: string) => void;
  onLoaded?: (path: string, entries: CloudFile[]) => void;
  foldersOnly?: boolean;
  initialEntries?: CloudFile[];
}

/**
 * Loads folders on demand and remembers which ones are expanded. All callbacks
 * in the options must be stable. Open requests are aborted on unmount.
 */
export function useDirectoryTree({
  browse,
  errorKey,
  onError,
  onLoaded,
  foldersOnly = false,
  initialEntries,
}: DirectoryTreeOptions) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const [contents, setContents] = useState<Record<string, CloudFile[]>>(
    () => (initialEntries ? { '/': sortEntries(initialEntries) } : {}),
  );
  const [expanded, setExpandedState] = useState<Record<string, boolean>>({});
  const [loading, setLoading] = useState<Record<string, boolean>>({});
  // The refs hold the current values for callbacks that must stay stable.
  const contentsRef = useRef(contents);
  const expandedRef = useRef(expanded);
  const requestsRef = useRef(new Map<string, AbortController>());

  useEffect(() => {
    const requests = requestsRef.current;
    return () => {
      requests.forEach((controller) => controller.abort());
      requests.clear();
    };
  }, []);

  const updateContents = useCallback((next: Record<string, CloudFile[]>) => {
    contentsRef.current = next;
    setContents(next);
  }, []);

  const updateExpanded = useCallback((next: Record<string, boolean>) => {
    expandedRef.current = next;
    setExpandedState(next);
  }, []);

  /** Loads a folder once. With force it is loaded again, replacing an open request. */
  const load = useCallback(async (path: string, force = false) => {
    const requests = requestsRef.current;
    if (!force && (requests.has(path) || contentsRef.current[path])) return;

    requests.get(path)?.abort();
    const controller = new AbortController();
    requests.set(path, controller);
    setLoading((prev) => ({ ...prev, [path]: true }));
    try {
      const result = await browse(path, controller.signal);
      if (controller.signal.aborted) return;
      if (result.ok === false) {
        throw new Error(apiErrorMessage(result, translateApiError, t(errorKey)));
      }
      const { data } = result;
      if (!data.success) {
        throw new Error(data.error_code ? translateApiError(data.error_code) : t(errorKey));
      }
      const listed = data.items || data.files || [];
      const entries = sortEntries(foldersOnly ? listed.filter((file) => file.is_dir) : listed);
      updateContents({ ...contentsRef.current, [path]: entries });
      onLoaded?.(path, entries);
    } catch (err) {
      if (controller.signal.aborted) return;
      logger.error('Failed to load directory', err);
      onError(err instanceof Error ? err.message : t(errorKey));
    } finally {
      // An aborted request was replaced by a newer one, or the tree is gone.
      if (requests.get(path) === controller) {
        requests.delete(path);
        setLoading((prev) => ({ ...prev, [path]: false }));
      }
    }
  }, [browse, errorKey, foldersOnly, onError, onLoaded, t, translateApiError, updateContents]);

  const expand = useCallback((path: string) => {
    updateExpanded({ ...expandedRef.current, [path]: true });
  }, [updateExpanded]);

  const toggleExpand = useCallback((path: string) => {
    const willExpand = !expandedRef.current[path];
    updateExpanded({ ...expandedRef.current, [path]: willExpand });
    if (willExpand) void load(path);
  }, [load, updateExpanded]);

  /** Forgets all folders, also those still loading, and loads the root again. */
  const refresh = useCallback(() => {
    requestsRef.current.forEach((controller) => controller.abort());
    requestsRef.current.clear();
    setLoading({});
    updateContents({});
    updateExpanded({});
    return load('/', true);
  }, [load, updateContents, updateExpanded]);

  return { contents, contentsRef, expanded, loading, load, expand, toggleExpand, refresh };
}
