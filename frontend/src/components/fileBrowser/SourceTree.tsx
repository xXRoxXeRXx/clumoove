import React from 'react';
import { useTranslation } from 'react-i18next';
import type { CloudFile } from '../../types';
import { useFormat } from '../../utils/format';
import {
  ArrowPathIcon as RefreshCw,
  CheckIcon as Check,
  ChevronDownIcon as ChevronDown,
  ChevronRightIcon as ChevronRight,
  FileIcon,
  FolderIcon as Folder,
  FolderOpenIcon as FolderOpen,
} from '../icons';
import { canExpandNode, isOneDrivePersonalVault } from './treeSelection';
import type { SourceTreeState } from './useSourceTree';

interface SourceTreeRowProps {
  file: CloudFile;
  depth: number;
  isExpanded: boolean;
  isSelected: boolean;
  isLoading: boolean;
  isPersonalVault: boolean;
  isFocused: boolean;
  formattedSize: string;
  expandLabel: string;
  collapseLabel: string;
  selectLabel: string;
  unavailableLabel: string;
  registerItem: (path: string, element: HTMLElement | null) => void;
  onExpand: (path: string) => void;
  onSelect: (path: string) => void;
  onFocus: (path: string) => void;
  canExpand?: boolean;
  displayName?: string;
  description?: string;
}

const SourceTreeRow = React.memo(function SourceTreeRow({
  file,
  depth,
  isExpanded,
  isSelected,
  isLoading,
  isPersonalVault,
  isFocused,
  formattedSize,
  expandLabel,
  collapseLabel,
  selectLabel,
  unavailableLabel,
  registerItem,
  onExpand,
  onSelect,
  onFocus,
  canExpand = true,
  displayName,
  description,
}: SourceTreeRowProps) {
  const showExpandButton = file.is_dir && canExpand;

  return (
    <div
      ref={(element) => registerItem(file.path, element)}
      role="treeitem"
      aria-level={depth + 1}
      aria-expanded={showExpandButton ? isExpanded : undefined}
      aria-selected={isSelected}
      tabIndex={isFocused ? 0 : -1}
      onFocus={() => onFocus(file.path)}
      className={`flex items-center gap-3 py-3.5 px-4 border-b border-[var(--color-border-light)] hover:bg-[var(--color-bg-tertiary)] transition-colors duration-150 ${
        isSelected ? "bg-[var(--color-bg-tertiary)] font-semibold" : ""
      }`}
      style={{ paddingLeft: `${depth * 20 + 16}px` }}
    >
      {showExpandButton ? (
        <button
          type="button"
          tabIndex={-1}
          className="w-5 h-5 flex items-center justify-center text-[var(--color-text-muted)] hover:text-[var(--color-text-primary)] transition-colors"
          onClick={() => !isPersonalVault && onExpand(file.path)}
          disabled={isPersonalVault}
          aria-label={isExpanded ? collapseLabel : expandLabel}
        >
          {isLoading ? (
            <RefreshCw className="w-3.5 h-3.5 animate-spin text-[var(--color-text-primary)]" />
          ) : isExpanded ? (
            <ChevronDown className="w-4 h-4 stroke-[2]" />
          ) : (
            <ChevronRight className="w-4 h-4 stroke-[2]" />
          )}
        </button>
      ) : (
        <span className="w-5" />
      )}

      <button
        type="button"
        tabIndex={-1}
        onClick={(event) => {
          event.stopPropagation();
          if (!isPersonalVault) onSelect(file.path);
        }}
        disabled={isPersonalVault}
        className="flex items-center justify-center shrink-0"
        aria-label={isPersonalVault ? unavailableLabel : selectLabel}
        title={isPersonalVault ? unavailableLabel : undefined}
      >
        <span
          className={`w-4 h-4 border rounded flex items-center justify-center transition-all duration-200 ${
            isSelected
              ? "bg-[var(--color-bg-inverse)] text-[var(--color-text-inverse)] border-transparent"
              : "bg-[var(--color-bg-secondary)] border-[var(--color-border)] hover:border-[var(--color-border)]"
          }`}
        >
          {isSelected && (
            <Check className="w-3 h-3 text-[var(--color-text-inverse)] stroke-[3.5]" />
          )}
        </span>
      </button>

      <span className="shrink-0">
        {file.is_dir ? (
          showExpandButton && isExpanded ? (
            <FolderOpen className="w-5 h-5 text-[var(--color-text-secondary)]" />
          ) : (
            <Folder className="w-5 h-5 text-[var(--color-text-secondary)]" />
          )
        ) : (
          <FileIcon name={file.name} className="w-5 h-5 shrink-0" />
        )}
      </span>
      <div className="flex flex-col flex-grow min-w-0 py-0.5">
        <span
          className={`text-[12px] truncate leading-normal ${
            isPersonalVault
              ? "text-[var(--color-text-muted)]"
              : isSelected
                ? "text-[var(--color-text-primary)] font-bold"
                : "text-[var(--color-text-primary)]"
          }`}
        >
          {displayName || file.name}
          {isPersonalVault && (
            <span className="ml-2 text-[10px]">{unavailableLabel}</span>
          )}
        </span>
        {description && (
          <span className="text-[11px] text-[var(--color-text-muted)] truncate leading-tight mt-0.5">
            {description}
          </span>
        )}
      </div>
      {!file.is_dir && (
        <span className="ui-badge ui-badge-muted text-[10px] font-bold px-2 py-0.5 rounded">
          {formattedSize}
        </span>
      )}
    </div>
  );
});

/** The folders and files of the source with a checkbox for each entry. */
export function SourceTree({ tree }: { tree: SourceTreeState }) {
  const { t } = useTranslation();
  const { formatBytes } = useFormat();
  const { contents, expanded, loading, selection, navigation, isImmich, toggleExpand, toggleSelect } = tree;
  const rootEntries = contents['/'] || [];

  const renderNode = (file: CloudFile, depth: number = 0) => {
    const canExpand = canExpandNode(file, isImmich);
    const isExpanded = canExpand && !!expanded[file.path];
    const isSelected = !!selection[file.path];
    const isLoading = !!loading[file.path];
    const children = contents[file.path] || [];
    const isPersonalVault = isOneDrivePersonalVault(file);

    let displayName = file.name;
    let description: string | undefined;

    if (isImmich) {
      if (file.path === "/Library") {
        displayName = t("fileBrowser.immichLibrary");
        description = t("fileBrowser.immichLibrarySubtitle");
      } else if (file.path === "/Albums") {
        displayName = t("fileBrowser.immichAlbums");
        description = t("fileBrowser.immichAlbumsSubtitle");
      } else if (file.path.startsWith("/Albums/")) {
        description = t("fileBrowser.immichAlbumSubtitle");
      }
    }

    return (
      <div key={file.path} className="select-none font-sans text-xs">
        <SourceTreeRow
          file={file}
          depth={depth}
          isExpanded={isExpanded}
          isSelected={isSelected}
          isLoading={isLoading}
          isPersonalVault={isPersonalVault}
          isFocused={navigation.focusedPath === file.path}
          formattedSize={formatBytes(file.size)}
          expandLabel={t("common.expand", { name: displayName })}
          collapseLabel={t("common.collapse", { name: displayName })}
          selectLabel={`${t("common.select")} ${displayName}`}
          unavailableLabel={t("fileBrowser.personalVaultUnavailable")}
          registerItem={navigation.registerItem}
          onExpand={toggleExpand}
          onSelect={toggleSelect}
          onFocus={navigation.setFocusedPath}
          canExpand={canExpand}
          displayName={displayName}
          description={description}
        />

        {/* Children (Recursion) */}
        {file.is_dir && canExpand && isExpanded && children.length > 0 && (
          <div role="group" className="relative">
            {/* Visual connector left track */}
            <div className="absolute left-6.5 top-0 bottom-4.5 border-l border-[var(--color-border)]"></div>
            {children.map((child) => renderNode(child, depth + 1))}
          </div>
        )}

        {file.is_dir && canExpand && isExpanded && children.length === 0 && !isLoading && (
          <div className="text-[10px] text-[var(--color-text-muted)] italic py-2.5 pl-14 text-left">
            {t("fileBrowser.emptyDir")}
          </div>
        )}
      </div>
    );
  };

  if (rootEntries.length === 0) {
    return (
      <div className="flex flex-col items-center justify-center py-24 text-[var(--color-text-muted)] gap-2">
        <Folder className="w-10 h-10 text-[var(--color-text-muted)]" />
        <p className="text-xs italic text-[var(--color-text-muted)]">
          {t("fileBrowser.noFiles")}
        </p>
      </div>
    );
  }

  return (
    <div role="tree" aria-multiselectable="true" aria-label={t("fileBrowser.files")} onKeyDown={navigation.onKeyDown}>
      {rootEntries.map((file) => renderNode(file))}
    </div>
  );
}
