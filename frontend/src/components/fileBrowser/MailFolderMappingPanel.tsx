import React, { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import {
  ArrowRightIcon as ArrowRight,
  ArrowPathIcon as RefreshCw,
  FolderIcon as Folder,
} from "../icons";
import type { MailFolder } from "../../api/migrations";
import { Button } from "../Button";

const CUSTOM_OPTION_VALUE = "__custom__";

export interface MailFolderMappingPanelProps {
  sourceFolders: MailFolder[];
  targetFolders: MailFolder[];
  selectedFolders: Record<string, boolean>;
  mapping: Record<string, string>;
  loading: boolean;
  error: string | null;
  onToggleFolder: (path: string) => void;
  onChangeMapping: (sourcePath: string, targetPath: string) => void;
  onRetry: () => void;
}

const KNOWN_ROLES = new Set(["inbox", "sent", "drafts", "archive", "junk", "trash"]);

export const MailFolderMappingPanel: React.FC<MailFolderMappingPanelProps> = ({
  sourceFolders,
  targetFolders,
  selectedFolders,
  mapping,
  loading,
  error,
  onToggleFolder,
  onChangeMapping,
  onRetry,
}) => {
  const { t } = useTranslation();
  const [customEditing, setCustomEditing] = useState<Record<string, boolean>>({});

  const selectableSourceFolders = useMemo(
    () => sourceFolders.filter((f) => !f.no_select),
    [sourceFolders],
  );

  const selectableTargetPaths = useMemo(() => {
    const seen = new Set<string>();
    const paths: string[] = [];
    for (const f of targetFolders) {
      if (f.no_select || !f.path || seen.has(f.path)) continue;
      seen.add(f.path);
      paths.push(f.path);
    }
    return paths;
  }, [targetFolders]);

  const targetCounts = useMemo(() => {
    const counts: Record<string, number> = {};
    for (const f of selectableSourceFolders) {
      if (!selectedFolders[f.path]) continue;
      const target = (mapping[f.path] || f.path).trim();
      if (!target) continue;
      counts[target] = (counts[target] || 0) + 1;
    }
    return counts;
  }, [selectableSourceFolders, selectedFolders, mapping]);

  if (loading) {
    return (
      <div className="flex flex-col items-center justify-center py-20 text-[var(--color-text-muted)] gap-3">
        <RefreshCw className="w-7 h-7 text-[var(--color-text-primary)] animate-spin" />
        <p className="text-xs italic">{t("fileBrowser.mailMapping.loading")}</p>
      </div>
    );
  }

  if (error) {
    return (
      <div className="flex flex-col items-center justify-center py-16 text-center gap-3">
        <p className="text-sm text-[var(--color-error-text)]">{error}</p>
        <Button type="button" variant="secondary" size="sm" onClick={onRetry}>
          <RefreshCw className="w-4 h-4" />
          <span>{t("common.retry")}</span>
        </Button>
      </div>
    );
  }

  if (selectableSourceFolders.length === 0) {
    return (
      <div className="flex flex-col items-center justify-center py-16 text-[var(--color-text-muted)] gap-2">
        <Folder className="w-9 h-9 text-[var(--color-text-muted)]" />
        <p className="text-xs italic">{t("fileBrowser.mailMapping.empty")}</p>
      </div>
    );
  }

  const targetSet = new Set(selectableTargetPaths);

  return (
    <div className="space-y-4">
      <div className="rounded-lg border border-[var(--color-border-light)] bg-[var(--color-bg-secondary)]/50 px-4 py-3">
        <div className="text-xs font-bold uppercase tracking-wider text-[var(--color-text-primary)]">
          {t("fileBrowser.mailMapping.title")}
        </div>
        <p className="mt-1 text-xs text-[var(--color-text-muted)]">
          {t("fileBrowser.mailMapping.description")}
        </p>
      </div>

      <div className="divide-y divide-[var(--color-border-light)] rounded-lg border border-[var(--color-border)] bg-[var(--color-bg-secondary)]/30">
        <div className="hidden grid-cols-12 items-center gap-3 bg-[var(--color-bg-tertiary)]/60 px-4 py-2 text-[11px] font-bold uppercase tracking-wider text-[var(--color-text-muted)] sm:grid">
          <div className="col-span-6">{t("fileBrowser.mailMapping.sourceColumn")}</div>
          <div className="col-span-6">{t("fileBrowser.mailMapping.targetColumn")}</div>
        </div>

        {selectableSourceFolders.map((folder) => {
          const isSelected = !!selectedFolders[folder.path];
          const currentTarget = mapping[folder.path] ?? folder.path;
          const isCustomMode = !!customEditing[folder.path];
          const isMerged = isSelected && (targetCounts[currentTarget] || 0) > 1;
          const roleKey = folder.role && KNOWN_ROLES.has(folder.role) ? folder.role : null;

          return (
            <div
              key={folder.path}
              className={`grid grid-cols-1 items-center gap-3 px-4 py-3 transition-colors sm:grid-cols-12 ${
                isSelected ? "bg-[var(--color-bg-primary)]" : "opacity-65"
              }`}
            >
              <label className="col-span-1 flex items-center gap-3 cursor-pointer sm:col-span-6">
                <input
                  type="checkbox"
                  checked={isSelected}
                  onChange={() => onToggleFolder(folder.path)}
                  aria-label={t("fileBrowser.mailMapping.selectFolder", { folder: folder.path })}
                  className="h-4 w-4 rounded border-[var(--color-border)] accent-[var(--color-text-primary)]"
                />
                <Folder className="h-4 w-4 shrink-0 text-[var(--color-text-secondary)]" />
                <span className="text-xs font-medium text-[var(--color-text-primary)] break-all">
                  {folder.path}
                </span>
                {roleKey && (
                  <span className="ui-badge ui-badge-muted text-[10px] font-semibold px-2 py-0.5 shrink-0">
                    {t(`fileBrowser.mailMapping.roles.${roleKey}`)}
                  </span>
                )}
              </label>

              <div className="col-span-1 flex items-center gap-2 sm:col-span-6">
                <ArrowRight className="hidden h-4 w-4 shrink-0 text-[var(--color-text-muted)] sm:block" aria-hidden="true" />
                {isCustomMode ? (
                  <div className="flex flex-1 items-center gap-2">
                    <input
                      type="text"
                      value={currentTarget}
                      disabled={!isSelected}
                      onChange={(e) => onChangeMapping(folder.path, e.target.value)}
                      placeholder={t("fileBrowser.mailMapping.customTargetPlaceholder")}
                      aria-label={t("fileBrowser.mailMapping.targetFolderFor", { folder: folder.path })}
                      className="ui-input flex-1 py-1.5 text-xs"
                    />
                    <Button
                      type="button"
                      variant="secondary"
                      size="sm"
                      disabled={!isSelected}
                      onClick={() =>
                        setCustomEditing((prev) => ({ ...prev, [folder.path]: false }))
                      }
                    >
                      {t("fileBrowser.mailMapping.done")}
                    </Button>
                  </div>
                ) : (
                  <select
                    value={currentTarget}
                    disabled={!isSelected}
                    aria-label={t("fileBrowser.mailMapping.targetFolderFor", { folder: folder.path })}
                    onChange={(e) => {
                      if (e.target.value === CUSTOM_OPTION_VALUE) {
                        setCustomEditing((prev) => ({ ...prev, [folder.path]: true }));
                        return;
                      }
                      onChangeMapping(folder.path, e.target.value);
                    }}
                    className="ui-input flex-1 py-1.5 text-xs"
                  >
                    {!targetSet.has(currentTarget) && currentTarget && (
                      <option value={currentTarget}>
                        {currentTarget} {t("fileBrowser.mailMapping.newFolderSuffix")}
                      </option>
                    )}
                    {selectableTargetPaths.map((tp) => (
                      <option key={tp} value={tp}>
                        {tp}
                      </option>
                    ))}
                    <option value={CUSTOM_OPTION_VALUE}>
                      {t("fileBrowser.mailMapping.customOption")}
                    </option>
                  </select>
                )}
                {isMerged && (
                  <span className="ui-badge ui-badge-muted text-[10px] font-semibold px-2 py-0.5 shrink-0">
                    {t("fileBrowser.mailMapping.mergedBadge")}
                  </span>
                )}
              </div>
            </div>
          );
        })}
      </div>
    </div>
  );
};
