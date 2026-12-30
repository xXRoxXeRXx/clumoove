import { useId, useRef } from 'react';
import { Banner } from '@astryxdesign/core/Banner';
import { Card } from '@astryxdesign/core/Card';
import { useTranslation } from 'react-i18next';
import { useFocusTrap } from '../../hooks/useFocusTrap';
import { Button } from '../Button';
import {
  ArrowPathIcon as RefreshCw,
  CheckIcon as Check,
  ChevronDownIcon as ChevronDown,
  ChevronRightIcon as ChevronRight,
  FolderIcon as Folder,
  FolderOpenIcon as FolderOpen,
  FolderPlusIcon as FolderPlus,
  XMarkIcon as X,
} from '../icons';
import type { TargetFolderPickerState } from './useTargetFolderPicker';

/** Dialog to select the target folder. Render it only while the picker is open. */
export function TargetFolderDialog({ picker }: { picker: TargetFolderPickerState }) {
  const { t } = useTranslation();
  const dialogRef = useRef<HTMLDivElement>(null);
  const closeButtonRef = useRef<HTMLButtonElement>(null);
  const titleId = useId();
  const nameInputId = useId();
  const { contents, expanded, loading, navigation, select, targetDir, toggleExpand } = picker;

  useFocusTrap(dialogRef, closeButtonRef, picker.close);

  const renderNode = (path: string, name: string, depth: number) => {
    const isExpanded = !!expanded[path];
    const isSelected = targetDir === path;
    const isLoading = !!loading[path];
    const children = contents[path] || [];

    return (
      <div key={path} className="select-none font-sans text-xs">
        {/* Row */}
        <div
          ref={(element) => navigation.registerItem(path, element)}
          role="treeitem"
          aria-level={depth + 1}
          aria-expanded={isExpanded}
          aria-selected={isSelected}
          tabIndex={navigation.focusedPath === path ? 0 : -1}
          onFocus={() => navigation.setFocusedPath(path)}
          className={`flex items-center gap-2.5 py-2 px-3 border-b border-[var(--color-border-light)] hover:bg-[var(--color-bg-tertiary)] transition-colors duration-150 rounded-md ${
            isSelected
              ? "bg-[var(--color-bg-secondary)] font-bold border border-[var(--color-border)] text-[var(--color-text-primary)]"
              : ""
          }`}
          style={{ paddingLeft: `${depth * 16 + 12}px` }}
        >
          {/* Collapse/Expand Arrow */}
          <button
            type="button"
            tabIndex={-1}
            className="w-4 h-4 flex items-center justify-center text-[var(--color-text-muted)] hover:text-[var(--color-text-primary)] transition-colors"
            onClick={(e) => {
              e.stopPropagation();
              toggleExpand(path);
            }}
            aria-label={
              isExpanded
                ? t("common.collapse", { name })
                : t("common.expand", { name })
            }
          >
            {isLoading ? (
              <RefreshCw className="w-3 h-3 animate-spin text-[var(--color-text-primary)]" />
            ) : isExpanded ? (
              <ChevronDown className="w-3.5 h-3.5" />
            ) : (
              <ChevronRight className="w-3.5 h-3.5" />
            )}
          </button>

          {/* Icon */}
          <span className="text-[var(--color-text-primary)]">
            {isExpanded ? (
              <FolderOpen className="w-4 h-4 text-[var(--color-text-secondary)]" />
            ) : (
              <Folder className="w-4 h-4 text-[var(--color-text-secondary)]" />
            )}
          </span>

          {/* Name */}
          <button
            type="button"
            tabIndex={-1}
            className={`text-[11.5px] truncate flex-grow leading-normal py-0.5 text-left ${
              isSelected
                ? "text-[var(--color-text-primary)]"
                : "text-[var(--color-text-secondary)]"
            }`}
            onClick={() => select(path)}
            aria-pressed={isSelected}
          >
            {name}
          </button>

          {/* Select Indicator */}
          {isSelected && (
            <Check className="w-3.5 h-3.5 text-[var(--color-text-primary)] stroke-[3]" />
          )}
        </div>

        {/* Children (Recursion) */}
        {isExpanded && (
          <div role="group" className="relative">
            <div className="absolute left-[20px] top-0 bottom-3 border-l border-[var(--color-border)]"></div>
            {children.length > 0 ? (
              children.map((child) => renderNode(child.path, child.name, depth + 1))
            ) : isLoading ? null : (
              <div className="text-[10px] text-[var(--color-text-muted)] italic py-2 pl-[42px]">
                {t("fileBrowser.noSubdirs")}
              </div>
            )}
          </div>
        )}
      </div>
    );
  };

  return (
    <div className="fixed inset-0 bg-[var(--color-overlay)] z-[var(--layer-dialog)] flex items-center justify-center p-4">
      <div
        ref={dialogRef}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        tabIndex={-1}
        className="max-w-lg w-full max-h-[85vh] flex flex-col"
      >
        <Card padding={0} elevation="high" className="w-full max-h-[85vh] flex flex-col overflow-hidden text-left">
        {/* Modal Header */}
        <div className="p-5 border-b border-[var(--color-border-light)] flex items-center justify-between bg-[var(--color-bg-tertiary)]/50">
          <div>
            <h3
              id={titleId}
              className="font-display font-extrabold text-lg text-[var(--color-text-primary)] tracking-tight"
            >
              {t("fileBrowser.targetSelectTitle")}
            </h3>
            <p className="text-xs text-[var(--color-text-muted)] mt-0.5 uppercase tracking-wider">
              {t("fileBrowser.targetSelectSubtitle")}
            </p>
          </div>
          <div className="flex items-center gap-2">
            <Button
              variant="icon"
              size="sm"
              onClick={picker.refresh}
              ariaLabel={t("common.refresh")}
            >
              <RefreshCw className="w-4 h-4" />
            </Button>
            <Button
              ref={closeButtonRef}
              variant="icon"
              size="sm"
              onClick={picker.close}
              ariaLabel={t("paths.close")}
            >
              <X className="w-5 h-5" />
            </Button>
          </div>
        </div>

        {/* Modal Content - Directory Tree */}
        <div className="p-5 flex-grow overflow-y-auto min-h-[300px]">
          {picker.error && (
            <div className="mb-4" role="alert">
              <Banner status="error" title={picker.error} />
            </div>
          )}

          <div role="tree" aria-label={t("fileBrowser.targetSelectTitle")} onKeyDown={navigation.onKeyDown} className="border border-[var(--color-border)]/60 rounded-lg bg-[var(--color-bg-tertiary)]/30 p-2 overflow-x-auto max-h-[350px]">
            {renderNode("/", t("fileBrowser.mainDir"), 0)}
          </div>
        </div>

        {/* Folder creation form */}
        {picker.isNaming && (
          <form
            onSubmit={(e) => {
              e.preventDefault();
              void picker.createFolder();
            }}
            className="p-4 border-t border-[var(--color-border-light)] bg-[var(--color-bg-tertiary)]/50 flex items-center gap-3 text-left"
          >
            <div className="flex-grow space-y-1">
              <label htmlFor={nameInputId} className="block text-xs font-bold text-[var(--color-text-muted)] uppercase tracking-wider">
                {t("fileBrowser.mkdirIn", { path: targetDir })}
              </label>
              <input
                id={nameInputId}
                type="text"
                value={picker.newFolderName}
                onChange={(e) => picker.setNewFolderName(e.target.value)}
                placeholder={t("fileBrowser.mkdirPlaceholder")}
                className="ui-input w-full py-2 px-3 text-xs text-[var(--color-text-primary)]"
                autoFocus
              />
            </div>
            <div className="flex items-end gap-1.5 pt-5">
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={picker.creating}
                disabled={!picker.newFolderName.trim() || picker.creating}
              >
                {t("common.create")}
              </Button>
              <Button
                variant="secondary"
                size="sm"
                onClick={picker.cancelNaming}
              >
                {t("common.cancel")}
              </Button>
            </div>
          </form>
        )}

        {/* Modal Footer */}
        <div className="p-4 border-t border-[var(--color-border-light)] flex items-center justify-between bg-[var(--color-bg-tertiary)]/50">
          <div className="text-left max-w-[200px] md:max-w-[240px] space-y-0.5">
            <p className="text-xs text-[var(--color-text-muted)] font-bold uppercase tracking-wider">
              {t("fileBrowser.selectionLabel")}
            </p>
            <p className="text-[11px] text-[var(--color-text-primary)] truncate font-semibold">
              {targetDir}
            </p>
          </div>
          <div className="flex items-center gap-2">
            <Button
              variant="secondary"
              size="sm"
              onClick={picker.startNaming}
              title={t("fileBrowser.newFolderHint")}
            >
              <FolderPlus className="w-4 h-4" />
              <span>{t("fileBrowser.newFolder")}</span>
            </Button>
            <Button
              variant="primary"
              size="sm"
              onClick={picker.close}
            >
              {t("common.select")}
            </Button>
          </div>
        </div>
        </Card>
      </div>
    </div>
  );
}
