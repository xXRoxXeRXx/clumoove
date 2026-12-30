import { useCallback, useRef, useState, type KeyboardEvent } from 'react';

export interface TreeNavigationNode {
  path: string;
  depth: number;
  canExpand: boolean;
  isExpanded: boolean;
  /** A disabled node can have the focus, but cannot be expanded or activated. */
  isDisabled?: boolean;
}

interface TreeNavigationOptions {
  /** The visible nodes from top to bottom. */
  nodes: TreeNavigationNode[];
  onToggleExpand: (path: string) => void;
  onActivate: (path: string) => void;
}

/** Keyboard support of a tree with one tab stop, as in the ARIA tree pattern. */
export function useTreeNavigation({ nodes, onToggleExpand, onActivate }: TreeNavigationOptions) {
  const itemsRef = useRef(new Map<string, HTMLElement>());
  const [lastFocusedPath, setFocusedPath] = useState<string | null>(null);

  const focusedPath = lastFocusedPath !== null && nodes.some((node) => node.path === lastFocusedPath)
    ? lastFocusedPath
    : nodes[0]?.path ?? null;

  const registerItem = useCallback((path: string, element: HTMLElement | null) => {
    if (element) itemsRef.current.set(path, element);
    else itemsRef.current.delete(path);
  }, []);

  const onKeyDown = (event: KeyboardEvent<HTMLElement>) => {
    const currentIndex = nodes.findIndex((node) => node.path === focusedPath);
    if (currentIndex < 0) return;
    const current = nodes[currentIndex];
    const move = (index: number) => {
      const path = nodes[index]?.path;
      if (path === undefined) return;
      setFocusedPath(path);
      requestAnimationFrame(() => itemsRef.current.get(path)?.focus());
    };

    switch (event.key) {
      case 'ArrowDown':
        move(currentIndex + 1);
        break;
      case 'ArrowUp':
        move(currentIndex - 1);
        break;
      case 'ArrowRight':
        if (current.canExpand && !current.isExpanded && !current.isDisabled) {
          onToggleExpand(current.path);
        } else if (nodes[currentIndex + 1]?.depth === current.depth + 1) {
          move(currentIndex + 1);
        }
        break;
      case 'ArrowLeft':
        if (current.canExpand && current.isExpanded) {
          onToggleExpand(current.path);
        } else {
          move(nodes.findLastIndex((node, index) => index < currentIndex && node.depth < current.depth));
        }
        break;
      case 'Home':
        move(0);
        break;
      case 'End':
        move(nodes.length - 1);
        break;
      case 'Enter':
      case ' ':
        if (!current.isDisabled) onActivate(current.path);
        break;
      default:
        return;
    }
    event.preventDefault();
  };

  return { focusedPath, setFocusedPath, registerItem, onKeyDown };
}
