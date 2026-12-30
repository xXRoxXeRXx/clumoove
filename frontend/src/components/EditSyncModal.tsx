import React, { useState, useEffect, useId, useMemo, useRef } from "react";
import { Card } from "@astryxdesign/core/Card";
import {
  ArrowPathIcon as RefreshCw,
  CheckIcon as Check,
  FolderIcon as Folder,
  FolderOpenIcon as FolderOpen,
  XMarkIcon as X,
} from "./icons";
import { useTranslation } from "react-i18next";
import type { SyncJob } from "../types";
import { useFocusTrap } from "../hooks/useFocusTrap";
import { useApiError } from "../utils/apiError";
import { updateSyncBandwidth, updateSyncSchedule, updateSyncScope } from '../api/sync';
import { apiErrorMessage } from '../utils/apiClient';
import { logger } from "../utils/logger";
import { SelectedPathsViewer } from "./SelectedPathsViewer";
import { SyncOptionsForm } from "./SyncOptionsForm";
import { Button } from "./Button";
import { syncJobDirectorySource } from "./fileBrowser/directorySource";
import { SourceTree } from "./fileBrowser/SourceTree";
import { TargetFolderDialog } from "./fileBrowser/TargetFolderDialog";
import { createSavedSelection } from "./fileBrowser/treeSelection";
import { useSourceTree } from "./fileBrowser/useSourceTree";
import { useTargetFolderPicker } from "./fileBrowser/useTargetFolderPicker";

interface EditSyncModalProps {
  job: SyncJob;
  onClose: () => void;
  onSuccess: (updates: Partial<Pick<SyncJob, "selected_paths" | "target_dir" | "conflict_strategy" | "direction" | "delete_propagation" | "interval_minutes" | "bandwidth_limit_mbps">>, partial: boolean) => void;
}

export const EditSyncModal: React.FC<EditSyncModalProps> = ({
  job,
  onClose,
  onSuccess,
}) => {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const dialogRef = useRef<HTMLDivElement>(null);
  const closeButtonRef = useRef<HTMLButtonElement>(null);
  const titleId = useId();

  // Sync options state
  const [targetDir, setTargetDir] = useState<string>(job.target_dir || "/");
  const [conflictStrategy, setConflictStrategy] = useState<string>(job.conflict_strategy || "SKIP");
  const [direction, setDirection] = useState<"one_way" | "two_way">(job.direction || "one_way");
  const [deletePropagation, setDeletePropagation] = useState<boolean>(job.delete_propagation || false);
  const [intervalMinutes, setIntervalMinutes] = useState<number>(job.interval_minutes ?? 15);
  const [bandwidthLimit, setBandwidthLimit] = useState<number>(job.bandwidth_limit_mbps ?? 0);

  // Modal UI state
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const directorySource = useMemo(() => syncJobDirectorySource(job.id), [job.id]);
  const sourceTree = useSourceTree({
    source: directorySource,
    onError: setError,
    initialSelection: () => createSavedSelection(job.selected_paths),
    canSelectRoot: true,
  });
  const targetPicker = useTargetFolderPicker({ source: directorySource, targetDir, onSelect: setTargetDir });

  // An empty selected_paths array represents the whole source root, not an
  // empty selection. The root is selected explicitly, so that changing other
  // settings does not turn it into a list of the entries currently visible.
  const isWholeRootSelected = !!sourceTree.selection["/"];
  const pathsToMigrate = isWholeRootSelected ? [] : sourceTree.selectedPaths;

  // Load root folder on mount
  const { load: loadSource } = sourceTree;
  useEffect(() => {
    const timer = setTimeout(() => {
      void loadSource("/", true);
    }, 0);
    return () => clearTimeout(timer);
  }, [loadSource]);

  useFocusTrap(dialogRef, closeButtonRef, onClose, !targetPicker.isOpen);

  // Handle Save
  const handleSave = async () => {
    if (!isWholeRootSelected && pathsToMigrate.length === 0) {
      setError(t("fileBrowser.errors.selectOne"));
      return;
    }
    setSaving(true);
    setError(null);
    const committedUpdates: Partial<Pick<SyncJob, "selected_paths" | "target_dir" | "conflict_strategy" | "direction" | "delete_propagation" | "interval_minutes" | "bandwidth_limit_mbps">> = {};
    try {
      // Scope changes are committed independently by the API. Keep the parent in
      // sync if a later optional update fails so it never shows stale settings.
      const scopeRes = await updateSyncScope({ syncId: job.id, scope: {
          selected_paths: pathsToMigrate,
          target_dir: targetDir,
          conflict_strategy: conflictStrategy,
          direction: direction,
          delete_propagation: deletePropagation,
        } });
      if (scopeRes.ok === false) {
        throw new Error(apiErrorMessage(scopeRes, translateApiError, t("sync.createFailed")));
      }
      Object.assign(committedUpdates, {
        selected_paths: pathsToMigrate,
        target_dir: targetDir,
        conflict_strategy: conflictStrategy as SyncJob["conflict_strategy"],
        direction,
        delete_propagation: deletePropagation,
      });

      if (intervalMinutes !== (job.interval_minutes ?? 15)) {
        const schedRes = await updateSyncSchedule({ syncId: job.id, intervalMinutes });
        if (schedRes.ok === false) {
          throw new Error(apiErrorMessage(schedRes, translateApiError, t("sync.createFailed")));
        }
        committedUpdates.interval_minutes = intervalMinutes;
      }

      if (bandwidthLimit !== (job.bandwidth_limit_mbps ?? 0)) {
        const bwRes = await updateSyncBandwidth({ syncId: job.id, limitMbps: bandwidthLimit });
        if (bwRes.ok === false) {
          throw new Error(apiErrorMessage(bwRes, translateApiError, t("sync.createFailed")));
        }
        committedUpdates.bandwidth_limit_mbps = bandwidthLimit;
      }

      onSuccess(committedUpdates, false);
    } catch (err) {
      logger.error("Save error", err);
      if (Object.keys(committedUpdates).length > 0) {
        onSuccess(committedUpdates, true);
        return;
      }
      setError(err instanceof Error ? err.message : t("sync.createFailed"));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="fixed inset-0 bg-[var(--color-overlay)] z-[var(--layer-dialog)] flex items-center justify-center p-4 overflow-y-auto">
      <div
        ref={dialogRef}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        tabIndex={-1}
        className="w-full max-w-5xl relative max-h-[90vh] flex flex-col"
      >
        <Card padding={6} elevation="high" className="w-full max-h-[90vh] overflow-y-auto text-left">
          <div className="space-y-6">
        {/* Header */}
        <div className="flex items-center justify-between border-b border-[var(--color-border)]/50 pb-4">
          <h2 id={titleId} className="font-display text-xl font-semibold leading-none text-[var(--color-text-primary)]">
            {t("sync.editModalTitle")}
          </h2>
          <Button
            ref={closeButtonRef}
            variant="icon"
            size="sm"
            onClick={onClose}
            ariaLabel={t("common.close")}
          >
            <X className="w-5 h-5" />
          </Button>
        </div>

        {/* Source & Target Cards Grid */}
        <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
          {/* Source Card */}
          <Card padding={5}>
            <div className="space-y-4">
            <div className="flex items-center justify-between border-b border-[var(--color-border-light)] pb-2.5">
              <div className="flex items-center gap-2">
                <Folder className="w-4 h-4 text-[var(--color-text-secondary)] shrink-0" />
                <h3 className="font-display font-bold text-xs text-[var(--color-text-primary)] uppercase tracking-wider">
                  {t("migrations.source")}
                </h3>
              </div>
              <span className="ui-badge ui-badge-muted text-[10px] font-bold px-2.5 py-0.5">
              {isWholeRootSelected
                ? t("sync.wholeRoot")
                : t("fileBrowser.itemCount", { count: pathsToMigrate.length })}
              </span>
            </div>

            <div className="space-y-2">
              <div className="font-extrabold text-sm text-[var(--color-text-primary)] capitalize">
                {job.source_provider}
              </div>
              <div className="text-xs text-[var(--color-text-muted)] break-all leading-normal">
                {job.source_url || t("migrations.oauth")}
              </div>
              <SelectedPathsViewer paths={pathsToMigrate} maxVisible={3} />
            </div>
            </div>
          </Card>

          {/* Target Card */}
          <Card padding={5}>
            <div className="space-y-4">
            <div className="flex items-center justify-between border-b border-[var(--color-border-light)] pb-2.5">
              <div className="flex items-center gap-2">
                <Folder className="w-4 h-4 text-[var(--color-text-secondary)] shrink-0" />
                <h3 className="font-display font-bold text-xs text-[var(--color-text-primary)] uppercase tracking-wider">
                  {t("migrations.target")}
                </h3>
              </div>
              {job.target_provider !== "immich" && (
                <button
                  type="button"
                  onClick={targetPicker.open}
                  className="ui-link text-[10px] font-bold hover:text-[var(--color-text-secondary)] transition-colors cursor-pointer underline flex items-center gap-1"
                >
                  <FolderOpen className="w-3.5 h-3.5" />
                  <span>{t("fileBrowser.selectFolder")}</span>
                </button>
              )}
            </div>

            <div className="space-y-2">
              <div className="font-extrabold text-sm text-[var(--color-text-primary)] capitalize">
                {job.target_provider}
              </div>
              <div className="text-xs text-[var(--color-text-muted)] break-all leading-normal">
                {job.target_url || t("migrations.oauth")}
              </div>
              <div className="flex flex-wrap gap-1.5 pt-1">
                <span className="inline-flex items-center gap-1.5 rounded-[var(--radius-element)] border border-[var(--color-border)] bg-[var(--color-background-muted)] px-3 py-1.5 text-xs text-[var(--color-text-primary)] font-bold">
                  <Folder className="w-3.5 h-3.5 text-[var(--color-text-secondary)] shrink-0" />
                  <span>{targetDir || "/"}</span>
                </span>
              </div>
            </div>
            </div>
          </Card>
        </div>

        {/* Sync Options Form */}
        <SyncOptionsForm
          effectiveJobType="sync"
          direction={direction}
          setDirection={setDirection}
          deletePropagation={deletePropagation}
          setDeletePropagation={setDeletePropagation}
          conflictStrategy={conflictStrategy}
          setConflictStrategy={setConflictStrategy}
          intervalMinutes={intervalMinutes}
          setIntervalMinutes={setIntervalMinutes}
          bandwidthLimit={bandwidthLimit}
          setBandwidthLimit={setBandwidthLimit}
          isImmichTarget={job.target_provider === "immich"}
          targetDir={targetDir}
          openTargetBrowser={targetPicker.open}
          error={error}
          hideTargetDirConfig
        />

        {targetPicker.isOpen && job.target_provider !== "immich" && <TargetFolderDialog picker={targetPicker} />}

        {/* Source File Tree Card */}
        <Card padding={5}>
          <div className="flex flex-col">
          {/* Header Bar */}
          <div className="flex items-center justify-between border-b border-[var(--color-border-light)] pb-4 mb-4 gap-4">
            <div className="flex items-center gap-2">
              <span className="text-xs font-bold uppercase tracking-wider text-[var(--color-text-primary)]">
                {t("fileBrowser.files")} ({pathsToMigrate.length})
              </span>
            </div>

            <div className="flex items-center gap-2 shrink-0">
              <Button
                variant="secondary"
                size="sm"
                onClick={sourceTree.clearSelection}
                title={t("common.deselectAll")}
              >
                <X className="w-4 h-4" />
                <span>{t("common.deselectAll")}</span>
              </Button>

              <Button
                variant="icon"
                size="sm"
                onClick={() => void sourceTree.refresh()}
                ariaLabel={t("common.refresh")}
              >
                <RefreshCw className={`w-4 h-4 ${sourceTree.loading["/"] ? "animate-spin" : ""}`} />
              </Button>
            </div>
          </div>

          <div className="flex-grow overflow-y-auto rounded-lg max-h-96">
            <div className="select-none font-sans text-xs">
              <div
                className={`flex items-center gap-3 py-3.5 px-4 border-b border-[var(--color-border-light)] hover:bg-[var(--color-bg-tertiary)] transition-colors duration-150 ${
                  isWholeRootSelected ? "bg-[var(--color-bg-tertiary)] font-semibold" : ""
                }`}
              >
                <span className="w-5" />
                <button
                  type="button"
                  onClick={() => sourceTree.toggleSelect("/")}
                  className="flex items-center justify-center cursor-pointer"
                  aria-label={t("sync.wholeRoot")}
                  aria-pressed={isWholeRootSelected}
                >
                  <div
                    className={`w-4.5 h-4.5 border rounded flex items-center justify-center transition-all duration-200 ${
                      isWholeRootSelected
                        ? "bg-[var(--color-bg-inverse)] text-[var(--color-text-inverse)] border-transparent"
                        : "bg-[var(--color-bg-secondary)] border-[var(--color-border)] hover:border-[var(--color-border)]"
                    }`}
                  >
                    {isWholeRootSelected && (
                      <Check className="w-3 h-3 text-[var(--color-text-inverse)] stroke-[3.5]" />
                    )}
                  </div>
                </button>
                <Folder className="w-5 h-5 text-[var(--color-text-secondary)] shrink-0" />
                <div className="min-w-0 flex-grow">
                  <p className="text-[12px] text-[var(--color-text-primary)] font-bold">
                    {t("sync.wholeRoot")}
                  </p>
                  <p className="text-[10px] text-[var(--color-text-muted)]">
                    {t("sync.wholeRootHelp")}
                  </p>
                </div>
              </div>
            </div>
            <SourceTree tree={sourceTree} />
          </div>
          </div>
        </Card>

        {/* Footer Actions */}
        <div className="flex items-center justify-end gap-3 pt-4 border-t border-[var(--color-border)]">
          <Button type="button" variant="secondary" onClick={onClose} disabled={saving}>
            {t("common.cancel")}
          </Button>
          <Button type="button" variant="primary" onClick={handleSave} disabled={saving}>
            {saving ? (
              <>
                <RefreshCw className="w-4 h-4 animate-spin" />
                <span>{t("common.saving")}</span>
              </>
            ) : (
              <>
                <Check className="w-4 h-4" />
                <span>{t("sync.saveChanges")}</span>
              </>
            )}
          </Button>
        </div>
          </div>
        </Card>
      </div>
    </div>
  );
};
