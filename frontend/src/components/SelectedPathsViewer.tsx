import React, { useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Badge } from '@astryxdesign/core/Badge';
import { Dialog, DialogHeader } from '@astryxdesign/core/Dialog';
import {
  CheckIcon as Check,
  ChevronDownIcon as ChevronDown,
  ChevronRightIcon as ChevronRight,
  EyeIcon as Eye,
  FileIcon,
  FolderIcon as Folder,
  FolderOpenIcon as FolderOpen,
  RectangleStackIcon as FolderTree,
  MagnifyingGlassIcon as Search,
  ClipboardDocumentIcon as Copy,
  ListBulletIcon as List,
  XMarkIcon as X,
} from './icons';
import { Button } from './Button';
import { getFileCategory, type FileCategory } from '../utils/fileIcons';

interface SelectedPathsViewerProps {
  paths?: string[];
  maxVisible?: number;
}

interface TreeNode {
  name: string;
  path: string;
  isDir: boolean;
  children: TreeNode[];
}

const getPathType = (path: string): FileCategory => getFileCategory(path);

const buildTreeFromPaths = (paths: string[], lng: string): TreeNode[] => {
  const rootNodes: TreeNode[] = [];
  const nodeMap = new Map<string, TreeNode>();

  paths.forEach((rawPath) => {
    if (!rawPath) return;
    const cleanPath = rawPath.startsWith('/') ? rawPath : `/${rawPath}`;
    const parts = cleanPath.split('/').filter(Boolean);
    const isDir = rawPath.endsWith('/') || getPathType(rawPath) === 'folder';

    let currentPath = '';
    let parentChildren = rootNodes;

    parts.forEach((part, idx) => {
      const isLast = idx === parts.length - 1;
      currentPath += `/${part}`;
      const nodeIsDir = isLast ? isDir : true;

      let existingNode = nodeMap.get(currentPath);
      if (!existingNode) {
        existingNode = {
          name: part,
          path: currentPath + (nodeIsDir ? '/' : ''),
          isDir: nodeIsDir,
          children: [],
        };
        nodeMap.set(currentPath, existingNode);
        parentChildren.push(existingNode);
      } else if (nodeIsDir && !existingNode.isDir) {
        existingNode.isDir = true;
      }
      parentChildren = existingNode.children;
    });
  });

  const sortNodes = (nodes: TreeNode[]) => {
    nodes.sort((a, b) => {
      if (a.isDir !== b.isDir) return a.isDir ? -1 : 1;
      return a.name.localeCompare(b.name, lng, { sensitivity: 'base' });
    });
    nodes.forEach((n) => {
      if (n.children.length > 0) sortNodes(n.children);
    });
  };

  sortNodes(rootNodes);
  return rootNodes;
};

interface VisibleTreeNode {
  node: TreeNode;
  depth: number;
}

const flattenTree = (nodes: TreeNode[], expanded: Record<string, boolean>, depth = 0): VisibleTreeNode[] =>
  nodes.flatMap((node) => [
    { node, depth },
    ...(node.isDir && expanded[node.path] !== false ? flattenTree(node.children, expanded, depth + 1) : []),
  ]);

export const SelectedPathsViewer: React.FC<SelectedPathsViewerProps> = ({
  paths,
  maxVisible = 3,
}) => {
  const { t, i18n } = useTranslation();
  const [isModalOpen, setIsModalOpen] = useState(false);
  const [searchQuery, setSearchQuery] = useState('');
  const [filterType, setFilterType] = useState<'all' | 'folders' | 'files'>('all');
  const [viewMode, setViewMode] = useState<'tree' | 'list'>('tree');
  const [copied, setCopied] = useState(false);
  const [expandedPaths, setExpandedPaths] = useState<Record<string, boolean>>({});
  const [focusedPath, setFocusedPath] = useState<string | null>(null);
  const copyTimeoutRef = useRef<number | null>(null);
  const treeItemRefs = useRef(new Map<string, HTMLDivElement>());

  const pathList = useMemo(() => paths || [], [paths]);
  const hasPaths = pathList.length > 0;

  const treeNodes = useMemo(() => buildTreeFromPaths(pathList, i18n.language), [pathList, i18n.language]);
  const visibleTreeNodes = useMemo(() => flattenTree(treeNodes, expandedPaths), [treeNodes, expandedPaths]);
  const resolvedFocusedPath = focusedPath && visibleTreeNodes.some(({ node }) => node.path === focusedPath)
    ? focusedPath
    : visibleTreeNodes[0]?.node.path ?? null;

  useEffect(() => () => {
    if (copyTimeoutRef.current !== null) window.clearTimeout(copyTimeoutRef.current);
  }, []);

  const visiblePaths = useMemo(() => {
    return hasPaths ? pathList.slice(0, maxVisible) : [];
  }, [pathList, hasPaths, maxVisible]);

  const hiddenCount = hasPaths ? Math.max(0, pathList.length - maxVisible) : 0;

  const stats = useMemo(() => {
    let folders = 0;
    let files = 0;
    pathList.forEach(p => {
      if (getPathType(p) === 'folder') {
        folders++;
      } else {
        files++;
      }
    });
    return { folders, files, total: pathList.length };
  }, [pathList]);

  const filteredPaths = useMemo(() => {
    return pathList.filter(p => {
      const type = getPathType(p);
      if (filterType === 'folders' && type !== 'folder') return false;
      if (filterType === 'files' && type === 'folder') return false;
      
      if (!searchQuery.trim()) return true;
      return p.toLowerCase().includes(searchQuery.toLowerCase().trim());
    });
  }, [pathList, filterType, searchQuery]);

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(pathList.join('\n'));
      setCopied(true);
      if (copyTimeoutRef.current !== null) window.clearTimeout(copyTimeoutRef.current);
      copyTimeoutRef.current = window.setTimeout(() => setCopied(false), 2000);
    } catch {
      // Fallback if clipboard API fails
    }
  };

  const toggleTreeNode = (path: string) => {
    setExpandedPaths((previous) => ({ ...previous, [path]: previous[path] === false }));
  };

  const focusTreeItem = (path: string) => {
    setFocusedPath(path);
    requestAnimationFrame(() => treeItemRefs.current.get(path)?.focus());
  };

  const handleTreeKeyDown = (event: React.KeyboardEvent<HTMLDivElement>) => {
    const currentIndex = visibleTreeNodes.findIndex(({ node }) => node.path === resolvedFocusedPath);
    if (currentIndex < 0) return;
    const current = visibleTreeNodes[currentIndex];
    const move = (index: number) => focusTreeItem(visibleTreeNodes[index].node.path);

    switch (event.key) {
      case 'ArrowDown':
        event.preventDefault();
        if (currentIndex < visibleTreeNodes.length - 1) move(currentIndex + 1);
        break;
      case 'ArrowUp':
        event.preventDefault();
        if (currentIndex > 0) move(currentIndex - 1);
        break;
      case 'ArrowRight':
        event.preventDefault();
        if (current.node.isDir && expandedPaths[current.node.path] === false) {
          toggleTreeNode(current.node.path);
        } else if (current.node.isDir && visibleTreeNodes[currentIndex + 1]?.depth === current.depth + 1) {
          move(currentIndex + 1);
        }
        break;
      case 'ArrowLeft': {
        event.preventDefault();
        if (current.node.isDir && expandedPaths[current.node.path] !== false) {
          toggleTreeNode(current.node.path);
          break;
        }
        for (let index = currentIndex - 1; index >= 0; index -= 1) {
          if (visibleTreeNodes[index].depth < current.depth) {
            move(index);
            break;
          }
        }
        break;
      }
      case 'Home':
        event.preventDefault();
        move(0);
        break;
      case 'End':
        event.preventDefault();
        move(visibleTreeNodes.length - 1);
        break;
      case 'Enter':
      case ' ':
        if (current.node.isDir) {
          event.preventDefault();
          toggleTreeNode(current.node.path);
        }
        break;
    }
  };

  const renderTreeNode = (node: TreeNode, depth: number): React.ReactNode => {
    const isExpanded = expandedPaths[node.path] !== false;

    return (
      <div key={node.path} className="select-none font-sans text-xs">
        <div
          ref={(element) => {
            if (element) treeItemRefs.current.set(node.path, element);
            else treeItemRefs.current.delete(node.path);
          }}
          role="treeitem"
          aria-level={depth + 1}
          aria-expanded={node.isDir ? isExpanded : undefined}
          tabIndex={resolvedFocusedPath === node.path ? 0 : -1}
          className="flex items-center gap-2.5 py-1.5 px-2 hover:bg-[var(--color-bg-tertiary)] cursor-pointer transition-colors duration-150 rounded-lg group"
          style={{ paddingLeft: `${depth * 16 + 8}px` }}
          onFocus={() => setFocusedPath(node.path)}
          onClick={() => { if (node.isDir) toggleTreeNode(node.path); }}
        >
          {node.isDir ? (
            <span className="w-4 h-4 flex items-center justify-center text-[var(--color-text-muted)] group-hover:text-[var(--color-text-primary)] transition-colors" aria-hidden="true">
              {isExpanded ? <ChevronDown className="w-3.5 h-3.5" /> : <ChevronRight className="w-3.5 h-3.5" />}
            </span>
          ) : <span className="w-4 h-4" aria-hidden="true" />}
          <span className="shrink-0" aria-hidden="true">
            {node.isDir ? (isExpanded ? <FolderOpen className="w-4 h-4 text-[var(--color-text-secondary)]" /> : <Folder className="w-4 h-4 text-[var(--color-text-secondary)]" />) : <FileIcon name={node.name} className="w-4 h-4 shrink-0" />}
          </span>
          <span className="text-[11.5px] text-[var(--color-text-primary)] truncate flex-grow leading-normal py-0.5">{node.name}</span>
        </div>
        {node.isDir && isExpanded && node.children.length > 0 && (
          <div role="group" className="relative">
            <div className="absolute left-[15px] top-0 bottom-2.5 border-l border-[var(--color-border)]/60" />
            {node.children.map((child) => renderTreeNode(child, depth + 1))}
          </div>
        )}
      </div>
    );
  };

  return (
    <>
      <div className="flex flex-wrap items-center gap-1.5 pt-1">
        {hasPaths ? (
          <>
            {visiblePaths.map((p) => (
              <Badge
                key={p}
                variant="neutral"
                icon={<FileIcon name={p} className="w-3.5 h-3.5 shrink-0" />}
                label={<span className="max-w-[180px] truncate block" title={p}>{p}</span>}
              />
            ))}

            {hiddenCount > 0 && (
              <Button
                variant="secondary"
                size="sm"
                aria-haspopup="dialog"
                onClick={() => setIsModalOpen(true)}
              >
                <Eye className="w-3 h-3" />
                <span>{t('paths.moreItems', { count: hiddenCount })}</span>
              </Button>
            )}
          </>
        ) : (
          <Badge
            variant="neutral"
            icon={<Folder className="w-3.5 h-3.5 shrink-0" />}
            label="/"
          />
        )}
      </div>

      {/* Modal Dialog */}
      {isModalOpen && (
      <Dialog
        isOpen
        onOpenChange={setIsModalOpen}
        width={576}
        maxHeight="85dvh"
        padding={0}
      >
        <div className="flex max-h-[85dvh] flex-col overflow-hidden">
          <DialogHeader
            title={t('paths.modalTitle', { count: stats.total })}
            subtitle={`${stats.folders} ${t('paths.foldersNoun')} • ${stats.files} ${t('paths.filesNoun')}`}
            onOpenChange={setIsModalOpen}
            hasDivider
            className="shrink-0 p-4"
          />

          {/* Controls: Search & View Switcher & Tabs */}
          <div className="p-4 border-b border-[var(--color-border)] space-y-3 bg-[var(--color-background-surface)]">
            <div className="flex items-center gap-2">
              <div className="relative flex-grow">
                <Search className="w-4 h-4 text-[var(--color-text-secondary)] absolute left-3 top-1/2 -translate-y-1/2" />
                <input
                  type="text"
                  value={searchQuery}
                  onChange={(e) => setSearchQuery(e.target.value)}
                  placeholder={t('paths.searchPlaceholder')}
                  aria-label={t('paths.searchLabel')}
                  className="ui-input w-full py-2 pl-9 pr-8 text-sm text-[var(--color-text-primary)]"
                />
                {searchQuery && (
                  <button
                    type="button"
                    onClick={() => setSearchQuery('')}
                    className="absolute right-3 top-1/2 -translate-y-1/2 text-[var(--color-text-secondary)] hover:text-[var(--color-text-primary)]"
                    aria-label={t('paths.close')}
                  >
                    <X className="w-3.5 h-3.5" />
                  </button>
                )}
              </div>

              <div className="flex bg-[var(--color-background-muted)] border border-[var(--color-border)] p-1 rounded-[var(--radius-element)] shrink-0" role="group" aria-label={t('paths.viewModeLabel')}>
                <button
                  type="button"
                  onClick={() => setViewMode('tree')}
                  aria-pressed={viewMode === 'tree'}
                  className={`ui-touch-target p-1.5 rounded-[var(--radius-inner)] transition-colors cursor-pointer ${
                    viewMode === 'tree'
                      ? 'bg-[var(--color-background-inverted)] text-[var(--color-on-accent)]'
                      : 'text-[var(--color-text-secondary)] hover:text-[var(--color-text-primary)]'
                  }`}
                  title={t('paths.treeView')}
                  aria-label={t('paths.treeView')}
                >
                  <FolderTree className="w-4 h-4" />
                </button>
                <button
                  type="button"
                  onClick={() => setViewMode('list')}
                  aria-pressed={viewMode === 'list'}
                  className={`ui-touch-target p-1.5 rounded-[var(--radius-inner)] transition-colors cursor-pointer ${
                    viewMode === 'list'
                      ? 'bg-[var(--color-background-inverted)] text-[var(--color-on-accent)]'
                      : 'text-[var(--color-text-secondary)] hover:text-[var(--color-text-primary)]'
                  }`}
                  title={t('paths.listView')}
                  aria-label={t('paths.listView')}
                >
                  <List className="w-4 h-4" />
                </button>
              </div>
            </div>

            {viewMode === 'list' && (
              <div className="flex items-center gap-1.5 text-xs">
                <Button variant={filterType === 'all' ? 'primary' : 'secondary'} size="sm" aria-pressed={filterType === 'all'} onClick={() => setFilterType('all')}>
                  {t('paths.filterAll', { count: stats.total })}
                </Button>
                <Button variant={filterType === 'folders' ? 'primary' : 'secondary'} size="sm" aria-pressed={filterType === 'folders'} onClick={() => setFilterType('folders')}>
                  {t('paths.filterFolders', { count: stats.folders })}
                </Button>
                <Button variant={filterType === 'files' ? 'primary' : 'secondary'} size="sm" aria-pressed={filterType === 'files'} onClick={() => setFilterType('files')}>
                  {t('paths.filterFiles', { count: stats.files })}
                </Button>
              </div>
            )}
          </div>

          {/* List / Tree Body */}
          <div className="flex-1 overflow-y-auto p-4 space-y-1.5 max-h-[50vh]">
            {viewMode === 'tree' && !searchQuery.trim() ? (
              treeNodes.length > 0 ? (
                <div role="tree" aria-label={t('paths.modalTitle', { count: stats.total })} onKeyDown={handleTreeKeyDown}>
                  {treeNodes.map((node) => renderTreeNode(node, 0))}
                </div>
              ) : (
                <div className="py-12 text-center text-xs text-[var(--color-text-secondary)] space-y-2">
                  <Folder className="w-8 h-8 mx-auto opacity-30" />
                  <p>{t('paths.noResults')}</p>
                </div>
              )
            ) : filteredPaths.length > 0 ? (
              filteredPaths.map((p) => {
                const type = getPathType(p);
                const isFold = type === 'folder';
                const ext = p.includes('.') ? p.split('.').pop()?.toUpperCase() : null;

                return (
                  <div
                    key={p}
                    className="flex items-center justify-between gap-3 px-3 py-2 rounded-[var(--radius-element)] border border-[var(--color-border)] bg-[var(--color-background-surface)] hover:bg-[var(--color-overlay-hover)] transition-colors"
                  >
                    <div className="flex items-center gap-2.5 min-w-0 flex-1">
                      <FileIcon name={p} className="w-4 h-4 shrink-0" />
                      <span className="text-xs text-[var(--color-text-primary)] truncate break-all select-all">
                        {p}
                      </span>
                    </div>

                    <Badge variant="neutral" label={isFold ? t('paths.folderType') : (ext || t('paths.fileType'))} />
                  </div>
                );
              })
            ) : (
              <div className="py-12 text-center text-xs text-[var(--color-text-secondary)] space-y-2">
                <Search className="w-8 h-8 mx-auto opacity-30" />
                <p>{t('paths.noResults')}</p>
              </div>
            )}
          </div>

          {/* Modal Footer */}
          <div className="flex items-center justify-between px-5 py-3.5 border-t border-[var(--color-border)] bg-[var(--color-background-surface)]">
            <Button variant="secondary" size="sm" onClick={handleCopy}>
              {copied ? (
                <>
                  <Check className="w-3.5 h-3.5 text-[var(--color-text-success)]" />
                  <span className="text-[var(--color-text-success)] font-semibold">{t('paths.copied')}</span>
                </>
              ) : (
                <>
                  <Copy className="w-3.5 h-3.5" />
                  <span>{t('paths.copyAll')}</span>
                </>
              )}
            </Button>

            <Button variant="primary" size="sm" onClick={() => setIsModalOpen(false)}>
              {t('paths.close')}
            </Button>
          </div>
        </div>
      </Dialog>
      )}
    </>
  );
};

