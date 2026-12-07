import type { CloudFile } from '../../types';

export function isOneDrivePersonalVault(file: CloudFile): boolean {
  return file.metadata?.custom_props?.onedrive_special_folder === 'vault';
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
        acc[file.path] = !isOneDrivePersonalVault(file);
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

function parentPath(path: string): string | null {
  const separator = path.lastIndexOf('/');
  return separator <= 0 ? null : path.slice(0, separator);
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
  const setLoadedSubtree = (path: string, selected: boolean) => {
    next[path] = selected;
    for (const child of directoryContents[path] || []) {
      if (isOneDrivePersonalVault(child)) {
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
  let excludedPath = filePath;
  let ancestorPath = parentPath(filePath);
  while (ancestorPath !== null) {
    // If this ancestor was the inclusive scope, replace it with all of its
    // other children. If it was already excluded, its existing child scopes
    // may contain earlier exclusions and must be preserved unchanged.
    if (prev[ancestorPath]) {
      for (const sibling of directoryContents[ancestorPath] || []) {
        if (sibling.path !== excludedPath && !isOneDrivePersonalVault(sibling)) {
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
        next[child.path] = !!prev[folderPath] && !isOneDrivePersonalVault(child);
      }
    }
  }
  return next;
}

export function deriveSelectedPaths(selectedPaths: Record<string, boolean>): string[] {
  const selectedKeys = Object.keys(selectedPaths).filter((path) => selectedPaths[path]);
  return selectedKeys.filter(
    (candidate) => !selectedKeys.some(
      (other) => other !== candidate && candidate.startsWith(`${other}/`),
    ),
  );
}

export function deriveSyncSelectedPaths(
  rootItems: CloudFile[],
  selectedPaths: Record<string, boolean>,
  pathsToMigrate: string[],
): string[] {
  const selectableRootItems = rootItems.filter((item) => !isOneDrivePersonalVault(item));
  const allRootSelected = selectableRootItems.length > 0
    && selectableRootItems.every((item) => selectedPaths[item.path]);
  return allRootSelected ? [] : pathsToMigrate;
}
