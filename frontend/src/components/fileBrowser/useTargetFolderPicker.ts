import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import type { CloudFile } from '../../types';
import { apiErrorMessage } from '../../utils/apiClient';
import { useApiError } from '../../utils/apiError';
import { logger } from '../../utils/logger';
import { joinPath, type DirectorySource } from './directorySource';
import { useDirectoryTree } from './useDirectoryTree';
import { useTreeNavigation, type TreeNavigationNode } from './useTreeNavigation';

interface TargetFolderPickerOptions {
  source: DirectorySource;
  targetDir: string;
  onSelect: (path: string) => void;
}

/** State of the dialog that selects the target folder and creates new ones. */
export function useTargetFolderPicker({ source, targetDir, onSelect }: TargetFolderPickerOptions) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const [isOpen, setIsOpen] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [isNaming, setIsNaming] = useState(false);
  const [newFolderName, setNewFolderName] = useState('');
  const [creating, setCreating] = useState(false);
  const createRequestRef = useRef<AbortController | null>(null);
  // False once the user selected another folder while the new one is created.
  const selectCreatedRef = useRef(false);

  useEffect(() => () => {
    createRequestRef.current?.abort();
    createRequestRef.current = null;
  }, []);

  const browse = useCallback((path: string, signal: AbortSignal) => {
    setError(null);
    return source.browseTarget(path, signal);
  }, [source]);

  const { contents, expanded, loading, load, expand, toggleExpand, refresh: refreshTree } = useDirectoryTree({
    browse,
    errorKey: 'fileBrowser.errors.loadTarget',
    onError: setError,
    foldersOnly: true,
  });

  const nodes = useMemo(() => {
    const visible: TreeNavigationNode[] = [];
    const addNode = (path: string, depth: number) => {
      const isExpanded = !!expanded[path];
      visible.push({ path, depth, canExpand: true, isExpanded });
      if (isExpanded) (contents[path] || []).forEach((child: CloudFile) => addNode(child.path, depth + 1));
    };
    addNode('/', 0);
    return visible;
  }, [contents, expanded]);

  const select = useCallback((path: string) => {
    selectCreatedRef.current = false;
    onSelect(path);
  }, [onSelect]);

  const navigation = useTreeNavigation({ nodes, onToggleExpand: toggleExpand, onActivate: select });

  const refresh = useCallback(() => {
    void refreshTree();
    expand('/');
  }, [expand, refreshTree]);

  const open = useCallback(() => {
    setIsOpen(true);
    refresh();
  }, [refresh]);

  const startNaming = useCallback(() => setIsNaming(true), []);

  /** Also cancels the creation of a folder that is still running. */
  const cancelNaming = useCallback(() => {
    createRequestRef.current?.abort();
    createRequestRef.current = null;
    setCreating(false);
    setIsNaming(false);
    setNewFolderName('');
  }, []);

  const close = useCallback(() => {
    setIsOpen(false);
    cancelNaming();
  }, [cancelNaming]);

  /** Creates the named folder in the selected one and selects it. */
  const createFolder = async () => {
    if (!newFolderName.trim() || createRequestRef.current) return;

    // Client-side defense-in-depth against path traversal. Strip path
    // separators and any ".." segments; the backend remains authoritative.
    const name = newFolderName.replace(/[/\\]/g, '').replaceAll('..', '').trim();
    if (!name) {
      setError(t('fileBrowser.errors.invalidFolderName'));
      return;
    }

    const parentPath = targetDir;
    const fallback = t('fileBrowser.errors.createFolder');
    const controller = new AbortController();
    createRequestRef.current = controller;
    selectCreatedRef.current = true;
    setCreating(true);
    setError(null);
    try {
      const result = await source.createTargetFolder(parentPath, name, controller.signal);
      if (controller.signal.aborted) return;
      if (result.ok === false) {
        throw new Error(apiErrorMessage(result, translateApiError, fallback));
      }
      if (!result.data?.success) {
        throw new Error(result.data?.error_code ? translateApiError(result.data.error_code) : fallback);
      }
      setIsNaming(false);
      setNewFolderName('');
      if (selectCreatedRef.current) onSelect(joinPath(parentPath, name));
      expand(parentPath);
      void load(parentPath, true);
    } catch (err) {
      if (controller.signal.aborted) return;
      logger.error('Failed to create target directory', err);
      setError(err instanceof Error ? err.message : fallback);
    } finally {
      if (createRequestRef.current === controller) {
        createRequestRef.current = null;
        setCreating(false);
      }
    }
  };

  return {
    isOpen,
    open,
    close,
    refresh,
    targetDir,
    select,
    contents,
    expanded,
    loading,
    toggleExpand,
    navigation,
    error,
    isNaming,
    startNaming,
    cancelNaming,
    newFolderName,
    setNewFolderName,
    creating,
    createFolder,
  };
}

export type TargetFolderPickerState = ReturnType<typeof useTargetFolderPicker>;
