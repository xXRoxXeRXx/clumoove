import { useCallback, useMemo, useState } from 'react';
import type { CloudFile } from '../../types';
import type { DirectorySource } from './directorySource';
import {
  canExpandNode,
  completeRootSelection,
  deriveSelectedPaths,
  inheritLoadedChildrenSelection,
  isOneDrivePersonalVault,
  resolveSelectionToggle,
} from './treeSelection';
import { useDirectoryTree } from './useDirectoryTree';
import { useTreeNavigation, type TreeNavigationNode } from './useTreeNavigation';

interface SourceTreeOptions {
  source: DirectorySource;
  /** Must be stable. */
  onError: (message: string) => void;
  initialSelection: () => Record<string, boolean>;
  /** The root entries, if they are already known. */
  initialFiles?: CloudFile[];
  isImmich?: boolean;
  /** Whether the whole root ("/") can be selected as an entry of its own. */
  canSelectRoot?: boolean;
}

/** State of the source tree: its folders, the selection and the keyboard focus. */
export function useSourceTree({
  source,
  onError,
  initialSelection,
  initialFiles,
  isImmich = false,
  canSelectRoot = false,
}: SourceTreeOptions) {
  const [selection, setSelection] = useState(initialSelection);

  const inheritSelection = useCallback((path: string, entries: CloudFile[]) => {
    setSelection((prev) => inheritLoadedChildrenSelection(prev, path, entries, isImmich));
  }, [isImmich]);

  const { contents, contentsRef, expanded, loading, load, toggleExpand, refresh } = useDirectoryTree({
    browse: source.browseSource,
    errorKey: 'fileBrowser.errors.loadDir',
    onError,
    onLoaded: inheritSelection,
    initialEntries: initialFiles,
  });

  const toggleSelect = useCallback((path: string) => {
    setSelection((prev) => {
      const next = resolveSelectionToggle(prev, path, contentsRef.current, isImmich);
      return canSelectRoot ? completeRootSelection(next, contentsRef.current['/'] || []) : next;
    });
  }, [canSelectRoot, contentsRef, isImmich]);

  const clearSelection = useCallback(() => setSelection({}), []);

  const nodes = useMemo(() => {
    const visible: TreeNavigationNode[] = [];
    const addEntries = (entries: CloudFile[], depth: number) => {
      for (const file of entries) {
        const canExpand = canExpandNode(file, isImmich);
        const isExpanded = canExpand && !!expanded[file.path];
        visible.push({ path: file.path, depth, canExpand, isExpanded, isDisabled: isOneDrivePersonalVault(file) });
        if (isExpanded) addEntries(contents[file.path] || [], depth + 1);
      }
    };
    addEntries(contents['/'] || [], 0);
    return visible;
  }, [contents, expanded, isImmich]);

  const navigation = useTreeNavigation({ nodes, onToggleExpand: toggleExpand, onActivate: toggleSelect });
  const selectedPaths = useMemo(() => deriveSelectedPaths(selection, contents), [selection, contents]);

  return {
    contents,
    expanded,
    loading,
    load,
    toggleExpand,
    refresh,
    /** Checkbox state by path. */
    selection,
    /** The shortest list of paths that describes the selection. */
    selectedPaths,
    toggleSelect,
    clearSelection,
    navigation,
    isImmich,
  };
}

export type SourceTreeState = ReturnType<typeof useSourceTree>;
