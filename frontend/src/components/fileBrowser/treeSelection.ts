import type { CloudFile } from '../../types';

export function isOneDrivePersonalVault(file: CloudFile): boolean {
  return file.metadata?.custom_props?.onedrive_special_folder === 'vault';
}

/** Spam and trash are skipped with their parent folder and only count if chosen themselves. */
export function isExcludedMailFolder(file: CloudFile): boolean {
  const role = file.metadata?.custom_props?.imap_role ?? file.metadata?.custom_props?.imap_special_use;
  return role === 'junk' || role === 'trash';
}

export function canExpandNode(file: CloudFile, isImmich: boolean): boolean {
  if (!file.is_dir) return false;
  if (isImmich) {
    return file.path === '/Albums';
  }
  return true;
}

export function createInitialSelectedPaths(
  initialFiles: CloudFile[],
  isImmich: boolean,
): Record<string, boolean> {
  return initialFiles.reduce(
    (acc, file) => {
      if (isImmich) {
        acc[file.path] = file.path === '/Library';
      } else {
        acc[file.path] = !isOneDrivePersonalVault(file) && !isExcludedMailFolder(file);
      }
      return acc;
    },
    {} as Record<string, boolean>,
  );
}

export function resolveImmichSelectionState(
  prev: Record<string, boolean>,
  filePath: string,
): Record<string, boolean> {
  const willBeSelected = !prev[filePath];
  const next = { ...prev, [filePath]: willBeSelected };

  if (filePath === '/Library' && willBeSelected) {
    next['/Albums'] = false;
    for (const key of Object.keys(next)) {
      if (key.startsWith('/Albums/')) {
        next[key] = false;
      }
    }
  } else if (filePath === '/Albums') {
    if (willBeSelected) {
      next['/Library'] = false;
    }
    for (const key of Object.keys(next)) {
      if (key.startsWith('/Albums/')) {
        next[key] = willBeSelected;
      }
    }
  } else if (filePath.startsWith('/Albums/')) {
    if (willBeSelected) {
      next['/Library'] = false;
    } else {
      next['/Albums'] = false;
    }
  }

  return next;
}

// "/" stands for the whole root. Only screens that offer it as a choice of its
// own ever select it; for the others it just stays unselected.
function parentPath(path: string): string | null {
  if (path === '/') return null;
  const separator = path.lastIndexOf('/');
  return separator <= 0 ? '/' : path.slice(0, separator);
}

function subtreePrefix(path: string): string {
  return path === '/' ? path : `${path}/`;
}

/** Selection of a saved sync job, where an empty list means the whole root. */
export function createSavedSelection(savedPaths: string[]): Record<string, boolean> {
  if (savedPaths.length === 0) return { '/': true };
  return Object.fromEntries(savedPaths.filter(Boolean).map((path) => [path, true]));
}

// A selected directory represents its complete recursive contents to the API.
// Keep the checkbox state compatible with that contract: excluding a descendant
// replaces every selected ancestor with its selected siblings.
export function resolveHierarchicalSelectionState(
  prev: Record<string, boolean>,
  filePath: string,
  directoryContents: Record<string, CloudFile[]>,
): Record<string, boolean> {
  const next = { ...prev };
  // Forget entries below the path first. They may not be loaded, and would
  // otherwise keep a state that contradicts their folder.
  for (const key of Object.keys(next)) {
    if (key !== filePath && key.startsWith(subtreePrefix(filePath))) delete next[key];
  }
  const setLoadedSubtree = (path: string, selected: boolean) => {
    next[path] = selected;
    for (const child of directoryContents[path] || []) {
      if (isOneDrivePersonalVault(child) || isExcludedMailFolder(child)) {
        next[child.path] = false;
        continue;
      }
      setLoadedSubtree(child.path, selected);
    }
  };

  if (!prev[filePath]) {
    setLoadedSubtree(filePath, true);
    return next;
  }

  setLoadedSubtree(filePath, false);
  const parent = parentPath(filePath);
  const entry = parent === null ? undefined : directoryContents[parent]?.find((file) => file.path === filePath);
  // The parent folder never included it, so the parent keeps its selection.
  if (entry && isExcludedMailFolder(entry)) return next;
  let excludedPath = filePath;
  let ancestorPath = parentPath(filePath);
  while (ancestorPath !== null) {
    // If this ancestor was the inclusive scope, replace it with all of its
    // other children. If it was already excluded, its existing child scopes
    // may contain earlier exclusions and must be preserved unchanged.
    if (prev[ancestorPath]) {
      for (const sibling of directoryContents[ancestorPath] || []) {
        if (sibling.path !== excludedPath && !isOneDrivePersonalVault(sibling) && !isExcludedMailFolder(sibling)) {
          setLoadedSubtree(sibling.path, true);
        }
      }
    }
    next[ancestorPath] = false;
    excludedPath = ancestorPath;
    ancestorPath = parentPath(ancestorPath);
  }
  return next;
}

export function resolveSelectionToggle(
  prev: Record<string, boolean>,
  filePath: string,
  directoryContents: Record<string, CloudFile[]>,
  isImmich: boolean,
): Record<string, boolean> {
  return isImmich
    ? resolveImmichSelectionState(prev, filePath)
    : resolveHierarchicalSelectionState(prev, filePath, directoryContents);
}

export function inheritLoadedChildrenSelection(
  prev: Record<string, boolean>,
  folderPath: string,
  items: CloudFile[],
  isImmich: boolean,
): Record<string, boolean> {
  const next = { ...prev };
  for (const child of items) {
    if (next[child.path] === undefined) {
      if (isImmich && folderPath === '/Albums') {
        next[child.path] = !!prev['/Albums'];
      } else {
        next[child.path] = !!prev[folderPath] && !isOneDrivePersonalVault(child) && !isExcludedMailFolder(child);
      }
    }
  }
  return next;
}

/**
 * Returns the shortest list of paths for a selection. The contents are needed to
 * list spam and trash in addition to a selected parent folder.
 */
export function deriveSelectedPaths(
  selectedPaths: Record<string, boolean>,
  directoryContents: Record<string, CloudFile[]> = {},
): string[] {
  const standalone = new Set(Object.values(directoryContents).flat().filter(isExcludedMailFolder).map((file) => file.path));
  const hasSelectedAncestor = (path: string) => {
    for (let ancestor = parentPath(path); ancestor !== null; ancestor = parentPath(ancestor)) {
      if (selectedPaths[ancestor]) return true;
    }
    return false;
  };
  return Object.keys(selectedPaths).filter((path) => selectedPaths[path] && (standalone.has(path) || !hasSelectedAncestor(path)));
}

function areAllRootItemsSelected(rootItems: CloudFile[], selectedPaths: Record<string, boolean>): boolean {
  const selectableRootItems = rootItems.filter((item) => !isOneDrivePersonalVault(item));
  return selectableRootItems.length > 0
    && selectableRootItems.every((item) => selectedPaths[item.path]);
}

/** Selects the whole root once each of its entries is selected. */
export function completeRootSelection(
  selectedPaths: Record<string, boolean>,
  rootItems: CloudFile[],
): Record<string, boolean> {
  return areAllRootItemsSelected(rootItems, selectedPaths) ? { ...selectedPaths, '/': true } : selectedPaths;
}

export function deriveSyncSelectedPaths(
  rootItems: CloudFile[],
  selectedPaths: Record<string, boolean>,
  pathsToMigrate: string[],
): string[] {
  return areAllRootItemsSelected(rootItems, selectedPaths) ? [] : pathsToMigrate;
}

export function deriveMailBackupSelectedPaths(
  rootItems: CloudFile[],
  pathsToMigrate: string[],
): string[] {
  const defaultSelection = createInitialSelectedPaths(rootItems, false);
  const defaultPaths = rootItems
    .filter((item) => defaultSelection[item.path])
    .map((item) => item.path);
  if (
    defaultPaths.length > 0 &&
    pathsToMigrate.length === defaultPaths.length &&
    defaultPaths.every((path) => pathsToMigrate.includes(path))
  ) {
    return ['/'];
  }
  return pathsToMigrate;
}
