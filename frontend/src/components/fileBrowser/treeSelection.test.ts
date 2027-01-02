import { describe, expect, it } from 'vitest';
import type { CloudFile } from '../../types';
import {
  canExpandNode,
  completeRootSelection,
  createInitialSelectedPaths,
  createSavedSelection,
  deriveSelectedPaths,
  deriveSyncSelectedPaths,
  inheritLoadedChildrenSelection,
  isOneDrivePersonalVault,
  resolveHierarchicalSelectionState,
  resolveImmichSelectionState,
  resolveSelectionToggle,
} from './treeSelection';

function makeFile(path: string, isDir: boolean, extra?: Partial<CloudFile>): CloudFile {
  const name = path.split('/').filter(Boolean).pop() ?? path;
  return {
    path,
    name,
    size: isDir ? 0 : 100,
    is_dir: isDir,
    hash: '',
    last_modified: '2026-01-01T00:00:00Z',
    ...extra,
  };
}

const vaultFolder = makeFile('/Personal Vault', true, {
  metadata: { custom_props: { onedrive_special_folder: 'vault' } },
});

describe('treeSelection', () => {
  it('identifies OneDrive Personal Vault and expandable nodes', () => {
    const normalDir = makeFile('/Docs', true);
    const normalFile = makeFile('/readme.txt', false);
    const immichAlbums = makeFile('/Albums', true);
    const immichLibrary = makeFile('/Library', true);

    expect(isOneDrivePersonalVault(vaultFolder)).toBe(true);
    expect(isOneDrivePersonalVault(normalDir)).toBe(false);

    expect(canExpandNode(normalDir, false)).toBe(true);
    expect(canExpandNode(normalFile, false)).toBe(false);
    expect(canExpandNode(immichAlbums, true)).toBe(true);
    expect(canExpandNode(immichLibrary, true)).toBe(false);
  });

  it('creates initial selection excluding OneDrive Personal Vault and selecting only /Library for Immich', () => {
    const standardFiles = [makeFile('/Docs', true), makeFile('/notes.txt', false), vaultFolder];
    expect(createInitialSelectedPaths(standardFiles, false)).toEqual({
      '/Docs': true,
      '/notes.txt': true,
      '/Personal Vault': false,
    });

    const immichFiles = [makeFile('/Library', true), makeFile('/Albums', true)];
    expect(createInitialSelectedPaths(immichFiles, true)).toEqual({
      '/Library': true,
      '/Albums': false,
    });
  });

  it('enforces Immich mutually-exclusive selection between /Library and /Albums/*', () => {
    // Selecting /Albums deselects /Library and selects loaded albums
    const initial = { '/Library': true, '/Albums': false, '/Albums/Trip': false, '/Albums/Family': false };
    const afterAlbums = resolveImmichSelectionState(initial, '/Albums');
    expect(afterAlbums).toEqual({
      '/Library': false,
      '/Albums': true,
      '/Albums/Trip': true,
      '/Albums/Family': true,
    });

    // Deselecting one album deselects /Albums parent
    const afterUncheckTrip = resolveImmichSelectionState(afterAlbums, '/Albums/Trip');
    expect(afterUncheckTrip).toEqual({
      '/Library': false,
      '/Albums': false,
      '/Albums/Trip': false,
      '/Albums/Family': true,
    });

    // Selecting /Library clears /Albums and all /Albums/*
    const afterLibrary = resolveImmichSelectionState(afterUncheckTrip, '/Library');
    expect(afterLibrary).toEqual({
      '/Library': true,
      '/Albums': false,
      '/Albums/Trip': false,
      '/Albums/Family': false,
    });

    // Selecting a single album clears /Library
    const afterSelectTrip = resolveImmichSelectionState(afterLibrary, '/Albums/Trip');
    expect(afterSelectTrip).toEqual({
      '/Library': false,
      '/Albums': false,
      '/Albums/Trip': true,
      '/Albums/Family': false,
    });
  });

  it('handles hierarchical subtree selection and ancestor-to-sibling replacement on exclusion', () => {
    const directoryContents: Record<string, CloudFile[]> = {
      '/Docs': [
        makeFile('/Docs/Work', true),
        makeFile('/Docs/Personal', true),
        vaultFolder,
      ],
      '/Docs/Work': [
        makeFile('/Docs/Work/a.txt', false),
        makeFile('/Docs/Work/b.txt', false),
      ],
    };

    // Selecting /Docs selects its loaded subtree except Personal Vault
    const selected = resolveHierarchicalSelectionState({ '/Docs': false }, '/Docs', directoryContents);
    expect(selected['/Docs']).toBe(true);
    expect(selected['/Docs/Work']).toBe(true);
    expect(selected['/Docs/Personal']).toBe(true);
    expect(selected['/Docs/Work/a.txt']).toBe(true);
    expect(selected['/Docs/Work/b.txt']).toBe(true);
    expect(selected['/Personal Vault']).toBe(false);

    // Excluding /Docs/Work/a.txt unchecks /Docs/Work and /Docs while keeping siblings selected
    const afterExcludeA = resolveHierarchicalSelectionState(selected, '/Docs/Work/a.txt', directoryContents);
    expect(afterExcludeA['/Docs']).toBe(false);
    expect(afterExcludeA['/Docs/Work']).toBe(false);
    expect(afterExcludeA['/Docs/Work/a.txt']).toBe(false);
    expect(afterExcludeA['/Docs/Work/b.txt']).toBe(true);
    expect(afterExcludeA['/Docs/Personal']).toBe(true);
    expect(afterExcludeA['/Personal Vault']).toBe(false);

    // Excluding /Docs/Work/b.txt preserves earlier exclusion on /Docs/Work/a.txt and keeps /Docs/Personal selected
    const afterExcludeB = resolveHierarchicalSelectionState(afterExcludeA, '/Docs/Work/b.txt', directoryContents);
    expect(afterExcludeB['/Docs']).toBe(false);
    expect(afterExcludeB['/Docs/Work']).toBe(false);
    expect(afterExcludeB['/Docs/Work/a.txt']).toBe(false);
    expect(afterExcludeB['/Docs/Work/b.txt']).toBe(false);
    expect(afterExcludeB['/Docs/Personal']).toBe(true);
  });

  it('drops the state of entries below a toggled folder that are not loaded', () => {
    const saved = createSavedSelection(['/Docs', '/Docs/Work/a.txt', '/Docs2/b.txt']);
    const deselected = resolveHierarchicalSelectionState(saved, '/Docs', {});
    expect(deriveSelectedPaths(deselected)).toEqual(['/Docs2/b.txt']);

    const reselected = resolveHierarchicalSelectionState({ '/Docs/a.txt': false }, '/Docs', {});
    const loaded = inheritLoadedChildrenSelection(reselected, '/Docs', [makeFile('/Docs/a.txt', false)], false);
    expect(loaded['/Docs/a.txt']).toBe(true);
  });

  it('treats a saved empty list as the whole root and replaces it when an entry is excluded', () => {
    const rootItems = [makeFile('/Docs', true), makeFile('/Photos', true), vaultFolder];
    const saved = createSavedSelection([]);
    expect(deriveSelectedPaths(saved)).toEqual(['/']);

    const loaded = inheritLoadedChildrenSelection(saved, '/', rootItems, false);
    expect(loaded).toEqual({ '/': true, '/Docs': true, '/Photos': true, '/Personal Vault': false });
    expect(deriveSelectedPaths(loaded)).toEqual(['/']);

    const excluded = resolveHierarchicalSelectionState(loaded, '/Docs', { '/': rootItems });
    expect(deriveSelectedPaths(excluded)).toEqual(['/Photos']);

    const whole = resolveHierarchicalSelectionState(excluded, '/', { '/': rootItems });
    expect(deriveSelectedPaths(whole)).toEqual(['/']);
    expect(deriveSelectedPaths(resolveHierarchicalSelectionState(whole, '/', { '/': rootItems }))).toEqual([]);
  });

  it('selects the whole root once all its selectable entries are selected', () => {
    const rootItems = [makeFile('/Docs', true), makeFile('/Photos', true), vaultFolder];
    expect(completeRootSelection({ '/Docs': true, '/Photos': true }, rootItems)['/']).toBe(true);
    expect(completeRootSelection({ '/Docs': true }, rootItems)['/']).toBeUndefined();
    expect(completeRootSelection({}, [])['/']).toBeUndefined();
  });

  it('derives the paths of a very large folder without comparing all pairs', () => {
    const selection = Object.fromEntries(Array.from({ length: 50_000 }, (_, i) => [`/Photos/${i}.jpg`, true]));
    const startedAt = performance.now();
    expect(deriveSelectedPaths(selection)).toHaveLength(50_000);
    // Comparing all pairs takes more than a minute.
    expect(performance.now() - startedAt).toBeLessThan(3000);
  });

  it('dispatches toggle through resolveSelectionToggle based on isImmich', () => {
    const nextImmich = resolveSelectionToggle({ '/Library': true, '/Albums': false }, '/Albums', {}, true);
    expect(nextImmich).toEqual({ '/Library': false, '/Albums': true });

    const nextStd = resolveSelectionToggle({ '/Docs': false }, '/Docs', {}, false);
    expect(nextStd).toEqual({ '/Docs': true });
  });

  it('inherits selection state when children are loaded for a folder', () => {
    const items = [makeFile('/Docs/a.txt', false), makeFile('/Docs/b.txt', false), vaultFolder];
    const next = inheritLoadedChildrenSelection({ '/Docs': true, '/Docs/a.txt': false }, '/Docs', items, false);
    expect(next).toEqual({
      '/Docs': true,
      '/Docs/a.txt': false, // preserves explicit existing state
      '/Docs/b.txt': true,
      '/Personal Vault': false,
    });

    const immichItems = [makeFile('/Albums/Trip', true)];
    expect(inheritLoadedChildrenSelection({ '/Albums': true }, '/Albums', immichItems, true)).toEqual({
      '/Albums': true,
      '/Albums/Trip': true,
    });
  });

  it('skips spam and trash below a selected mail folder until they are chosen', () => {
    const role = (imapRole: string) => ({ metadata: { custom_props: { imap_role: imapRole } } });
    const children = [makeFile('/[Gmail]/Gesendet', true, role('sent')), makeFile('/[Gmail]/Papierkorb', true, role('trash'))];
    const contents = { '/': [makeFile('/INBOX', true), makeFile('/[Gmail]', true)], '/[Gmail]': children };

    const loaded = inheritLoadedChildrenSelection({ '/INBOX': true, '/[Gmail]': true }, '/[Gmail]', children, false);
    expect(loaded['/[Gmail]/Gesendet']).toBe(true);
    expect(loaded['/[Gmail]/Papierkorb']).toBe(false);
    expect(deriveSelectedPaths(loaded, contents)).toEqual(['/INBOX', '/[Gmail]']);

    const withTrash = resolveHierarchicalSelectionState(loaded, '/[Gmail]/Papierkorb', contents);
    expect(deriveSelectedPaths(withTrash, contents)).toEqual(['/INBOX', '/[Gmail]', '/[Gmail]/Papierkorb']);
    expect(resolveHierarchicalSelectionState(withTrash, '/[Gmail]/Papierkorb', contents)).toEqual(loaded);

    const withoutParent = resolveHierarchicalSelectionState(loaded, '/[Gmail]', contents);
    const again = resolveHierarchicalSelectionState(withoutParent, '/[Gmail]', contents);
    expect(again['/[Gmail]/Papierkorb']).toBe(false);
  });

  it('derives minimal migration paths and sync paths', () => {
    const selected = {
      '/Docs': true,
      '/Docs/Work': true,
      '/Docs/Work/a.txt': true,
      '/Photos': true,
      '/Archive': false,
    };
    const paths = deriveSelectedPaths(selected);
    expect(paths).toEqual(['/Docs', '/Photos']);

    const rootItems = [makeFile('/Docs', true), makeFile('/Photos', true), vaultFolder];
    // All selectable root items selected -> empty syncSelectedPaths means sync everything
    expect(deriveSyncSelectedPaths(rootItems, selected, paths)).toEqual([]);

    // Partial root selection -> returns explicit paths
    const rootWithUnselected = [...rootItems, makeFile('/Archive', true)];
    expect(deriveSyncSelectedPaths(rootWithUnselected, selected, paths)).toEqual(['/Docs', '/Photos']);
  });
});
