import React, {
  useState,
  useMemo,
  useEffect,
  useCallback,
  useId,
  useRef,
} from "react";
import { Banner } from "@astryxdesign/core/Banner";
import { Card } from "@astryxdesign/core/Card";
import {
  ArrowLeftIcon as ArrowLeft,
  ArrowPathIcon as RefreshCw,
  BookOpenIcon as BookOpen,
  CalendarDaysIcon as Calendar,
  CheckIcon as Check,
  FolderIcon as Folder,
  FolderOpenIcon as FolderOpen,
  PlayIcon as Play,
  XMarkIcon as X,
} from "./icons";
import { isMailProvider, type CloudFile, type MigrationConfig } from "../types";
import { getTransferLimitEstimate } from "../utils/providerLimits";
import { useTranslation } from "react-i18next";
import { useApiError } from "../utils/apiError";
import { useFormat } from "../utils/format";
import { hasOutlookPermissions } from "../utils/oauth";
import { browseMigrationSource, fetchMailFolderMapping, type MailFolder } from '../api/migrations';
import { buildJobRequest, INCOMPLETE_ENCRYPTION, submitJob } from './fileBrowser/jobWorkflow';
import { DEFAULT_BACKUP_ENCRYPTION } from '../utils/passphrase';
import { connectionDirectorySource, sortEntries } from './fileBrowser/directorySource';
import { MailFolderMappingPanel } from './fileBrowser/MailFolderMappingPanel';
import { SourceTree } from './fileBrowser/SourceTree';
import { TargetFolderDialog } from './fileBrowser/TargetFolderDialog';
import {
  createInitialSelectedPaths,
  deriveMailBackupSelectedPaths,
  deriveSyncSelectedPaths,
} from './fileBrowser/treeSelection';
import { mailSelectionBytes, useMailFolderSizes } from './fileBrowser/mailFolderSizes';
import { useSourceTree } from './fileBrowser/useSourceTree';
import { useTargetFolderPicker } from './fileBrowser/useTargetFolderPicker';
import { logger } from "../utils/logger";
import { SelectedPathsViewer } from "./SelectedPathsViewer";
import { Button } from "./Button";
import { SyncOptionsForm } from "./SyncOptionsForm";
import { BackupEncryptionFields } from "./BackupEncryptionFields";
import { BackupOptionsForm } from "./BackupOptionsForm";

interface FileBrowserProps {
  initialFiles: CloudFile[];
  credentials: MigrationConfig;
  onBack: () => void;
  onStartSuccess: (id: string, isSync?: boolean, isBackup?: boolean) => void;
}

// toLocalInputValue formats a Date as a local-time datetime-local string
// (YYYY-MM-DDTHH:MM) without UTC conversion. datetime-local inputs expect the
// value in the user's local timezone, so using toISOString() (which is UTC)
// would shift the minimum by the timezone offset.
const toLocalInputValue = (date: Date): string => {
  const pad = (n: number) => String(n).padStart(2, "0");
  return (
    `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}` +
    `T${pad(date.getHours())}:${pad(date.getMinutes())}`
  );
};

const isAbortError = (error: unknown) =>
  error instanceof DOMException && error.name === "AbortError";

export const FileBrowser: React.FC<FileBrowserProps> = ({
  initialFiles,
  credentials,
  onBack,
  onStartSuccess,
}) => {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const { formatNumber } = useFormat();
  const isImmichSource = credentials.source_provider === "immich";
  const isImmichTarget = credentials.target_provider === "immich";
  const isMailSource = isMailProvider(credentials.source_provider);
  const isMailTarget = isMailProvider(credentials.target_provider);
  const isMailToMail = isMailSource && isMailTarget;
  const isMailExport = isMailSource && !isMailTarget;
  const hasMailEndpoint = isMailSource || isMailTarget;
  const hasImmichEndpoint = isImmichSource || isImmichTarget;
  const backupAvailable = !hasImmichEndpoint
    && !isMailTarget
    && Boolean(credentials.source_profile_id)
    && Boolean(credentials.target_profile_id);

  const supportsCalendars = useMemo(() => {
    const src = credentials.source_provider || "nextcloud";
    const tgt = credentials.target_provider || "nextcloud";
    const srcSupported =
      src === "nextcloud" ||
      src === "google" ||
      (src === "onedrive" && hasOutlookPermissions(credentials.source_oauth_scopes));
    return srcSupported && (tgt === "nextcloud" || tgt === "google");
  }, [credentials.source_provider, credentials.source_oauth_scopes, credentials.target_provider]);

  const supportsContacts = useMemo(() => {
    const src = credentials.source_provider || "nextcloud";
    const tgt = credentials.target_provider || "nextcloud";
    const srcSupported =
      src === "nextcloud" ||
      src === "google" ||
      (src === "onedrive" && hasOutlookPermissions(credentials.source_oauth_scopes));
    return srcSupported && (tgt === "nextcloud" || tgt === "google");
  }, [credentials.source_provider, credentials.source_oauth_scopes, credentials.target_provider]);

  const [activeTab, setActiveTab] = useState<
    "files" | "calendars" | "contacts"
  >("files");
  const [calendars, setCalendars] = useState<CloudFile[]>([]);
  const [contacts, setContacts] = useState<CloudFile[]>([]);
  const [loadingCalendars, setLoadingCalendars] = useState(false);
  const [loadingContacts, setLoadingContacts] = useState(false);
  const [selectedCalendars, setSelectedCalendars] = useState<
    Record<string, boolean>
  >({});
  const [selectedContacts, setSelectedContacts] = useState<
    Record<string, boolean>
  >({});
  const [mailSourceFolders, setMailSourceFolders] = useState<MailFolder[]>([]);
  const [mailTargetFolders, setMailTargetFolders] = useState<MailFolder[]>([]);
  const [mailSelectedFolders, setMailSelectedFolders] = useState<Record<string, boolean>>({});
  const [mailFolderMapping, setMailFolderMapping] = useState<Record<string, string>>({});
  const [loadingMailFolders, setLoadingMailFolders] = useState(false);
  const [mailFoldersError, setMailFoldersError] = useState<string | null>(null);

  const [conflictStrategy, setConflictStrategy] = useState("SKIP");
  const [threads, setThreads] = useState<number>(() => (isMailProvider(credentials.source_provider) ? 4 : 8));
  const [targetDir, setTargetDir] = useState("/");
  const [starting, setStarting] = useState(false);
  // A sync is persisted before its first pass is triggered. Keep its ID and
  // configuration for a same-form retry after a failed start. This is
  // intentionally component-local: leaving the form returns the user to the
  // persisted job list instead.
  const [pendingSync, setPendingSync] = useState<{
    id: string;
    configurationKey: string;
  } | null>(null);
  const [error, setError] = useState<string | null>(null);
  const directorySource = useMemo(() => connectionDirectorySource(credentials), [credentials]);
  const sourceTree = useSourceTree({
    source: directorySource,
    onError: setError,
    // All entries are selected by default.
    initialSelection: () => createInitialSelectedPaths(initialFiles, isImmichSource),
    initialFiles,
    isImmich: isImmichSource,
  });
  const { contents: directoryContents, selection: selectedPaths, selectedPaths: treeSelectedPaths } = sourceTree;
  const pathsToMigrate = useMemo(() => {
    if (!isMailToMail) return treeSelectedPaths;
    return mailSourceFolders
      .filter((f) => !f.no_select && mailSelectedFolders[f.path])
      .map((f) => f.path);
  }, [isMailToMail, mailSelectedFolders, mailSourceFolders, treeSelectedPaths]);
  // Folders have no size of their own, so a mailbox with a daily limit is measured.
  const mailFolderSizes = useMailFolderSizes(
    credentials,
    isMailSource && getTransferLimitEstimate(credentials.source_provider, credentials.target_provider) !== null,
  );
  const selectedTotalBytes = useMemo(() => {
    if (mailFolderSizes) return mailSelectionBytes(mailFolderSizes, pathsToMigrate, !isMailToMail);
    const selectedSet = new Set(pathsToMigrate);
    let sum = 0;
    for (const items of Object.values(directoryContents)) {
      for (const item of items) {
        if (selectedSet.has(item.path) && item.size > 0) {
          sum += item.size;
        }
      }
    }
    return sum;
  }, [directoryContents, isMailToMail, mailFolderSizes, pathsToMigrate]);
  const providerLimitEstimate = useMemo(
    () => getTransferLimitEstimate(
      credentials.source_provider,
      credentials.target_provider,
      selectedTotalBytes,
    ),
    [credentials.source_provider, credentials.target_provider, selectedTotalBytes],
  );
  const targetPicker = useTargetFolderPicker({ source: directorySource, targetDir, onSelect: setTargetDir });
  const sourcePanelId = useId();
  const calendarsPanelId = useId();
  const contactsPanelId = useId();
  const loadingCalendarsRef = useRef(loadingCalendars);
  const calendarsRef = useRef(calendars);
  const loadingContactsRef = useRef(loadingContacts);
  const contactsRef = useRef(contacts);
  const hasFetchedCalendarsRef = useRef(false);
  const hasFetchedContactsRef = useRef(false);
  const hasFetchedMailFoldersRef = useRef(false);
  const requestControllersRef = useRef(new Set<AbortController>());

  useEffect(() => {
    loadingCalendarsRef.current = loadingCalendars;
    calendarsRef.current = calendars;
    loadingContactsRef.current = loadingContacts;
    contactsRef.current = contacts;
  }, [loadingCalendars, calendars, loadingContacts, contacts]);

  const createRequestController = useCallback(() => {
    const controller = new AbortController();
    requestControllersRef.current.add(controller);
    return controller;
  }, []);

  const releaseRequestController = useCallback((controller: AbortController) => {
    requestControllersRef.current.delete(controller);
  }, []);

  useEffect(() => () => {
    requestControllersRef.current.forEach((controller) => controller.abort());
    requestControllersRef.current.clear();
  }, []);

  // Job type
  const [jobType, setJobType] = useState<"migration" | "sync" | "backup">("migration");
  const [direction, setDirection] = useState<"one_way" | "two_way">("one_way");
  const [intervalMinutes, setIntervalMinutes] = useState<number>(15);
  const [deletePropagation, setDeletePropagation] = useState<boolean>(false);
  // A profile change can introduce Immich or mail after another mode was
  // selected. Deriving the active mode keeps Immich migration-only, blocks sync
  // for mail endpoints, and allows scheduled backup whenever backupAvailable is
  // true (including mail sources backed up to file storage).
  const effectiveJobType: "migration" | "sync" | "backup" = hasImmichEndpoint
    ? "migration"
    : jobType === "sync" && hasMailEndpoint
      ? "migration"
      : jobType === "backup" && !backupAvailable
        ? "migration"
        : jobType;
  // Calendar and contact transfers are implemented by the one-off migration
  // endpoint. Sync jobs only persist file paths, so never expose resource
  // selections while creating a sync.
  const canSelectCalendars = effectiveJobType === "migration" && supportsCalendars;
  const canSelectContacts = effectiveJobType === "migration" && supportsContacts;
  const [backupCronExpression, setBackupCronExpression] = useState("0 2 * * *");
  const [backupTimezone, setBackupTimezone] = useState(() => Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC");
  const [backupRetentionCount, setBackupRetentionCount] = useState(7);
  // Holds the passphrase, so it must stay in memory only.
  const [backupEncryption, setBackupEncryption] = useState(DEFAULT_BACKUP_ENCRYPTION);
  const [incompleteEncryptionAttempts, setIncompleteEncryptionAttempts] = useState(0);

  // Scheduling state
  const [enableScheduling, setEnableScheduling] = useState(false);
  const [scheduledTime, setScheduledTime] = useState("");
  const [bandwidthLimit, setBandwidthLimit] = useState(0);

  const syncSelectedPaths = useMemo(() => {
    const rootItems = directoryContents["/"] || sortEntries(initialFiles);
    return deriveSyncSelectedPaths(rootItems, selectedPaths, pathsToMigrate);
  }, [directoryContents, initialFiles, selectedPaths, pathsToMigrate]);

  const syncConfigurationKey = useMemo(() => JSON.stringify({
    direction,
    intervalMinutes,
    conflictStrategy,
    deletePropagation,
    syncSelectedPaths,
    targetDir,
    threads,
    bandwidthLimit,
  }), [
    direction,
    intervalMinutes,
    conflictStrategy,
    deletePropagation,
    syncSelectedPaths,
    targetDir,
    threads,
    bandwidthLimit,
  ]);

  const backupSelectedPaths = useMemo(() => {
    if (!isMailSource) return pathsToMigrate;
    const rootItems = directoryContents["/"] || sortEntries(initialFiles);
    return deriveMailBackupSelectedPaths(rootItems, pathsToMigrate);
  }, [directoryContents, initialFiles, isMailSource, pathsToMigrate]);

  // Minimum selectable start time: now + 1 minute, formatted in the user's
  // local timezone (datetime-local inputs expect local time, not UTC).
  // Computed once via a useState lazy initializer to keep render pure
  // (no Date.now() called during render).
  const [minScheduledTime] = useState(() =>
    toLocalInputValue(new Date(Date.now() + 60000)),
  );

  const fetchCalendars = useCallback(
    async (force?: boolean) => {
      if (!force && (calendarsRef.current.length > 0 || loadingCalendarsRef.current)) return;
      const controller = createRequestController();
      setLoadingCalendars(true);
      try {
        const result = await browseMigrationSource({ signal: controller.signal, payload: {
            source_url: credentials.source_url,
            source_username: credentials.source_username,
            source_password: credentials.source_password,
            source_provider: credentials.source_provider,
            source_profile_id: credentials.source_profile_id,
            resource_type: "calendars",
          } });
        if (controller.signal.aborted) return;
        if (result.ok === false) {
          throw new Error(
            result.errorCode && !result.networkError
              ? translateApiError(result.errorCode)
              : t("fileBrowser.errors.loadCalendars"),
          );
        }
        const data = result.data;
        if (data.success) {
          const items = sortEntries(data.items || []);
          setCalendars(items);
          setSelectedCalendars((prev) => {
            const next = { ...prev };
            for (const c of items) {
              if (next[c.path] === undefined) next[c.path] = true;
            }
            return next;
          });
        }
      } catch (err) {
        if (controller.signal.aborted || isAbortError(err)) return;
        logger.error("Failed to load calendars", err);
      } finally {
        releaseRequestController(controller);
        if (!controller.signal.aborted) setLoadingCalendars(false);
      }
    },
    [
      createRequestController,
      credentials,
      releaseRequestController,
      t,
      translateApiError,
    ],
  );

  const fetchContacts = useCallback(
    async (force?: boolean) => {
      if (!force && (contactsRef.current.length > 0 || loadingContactsRef.current)) return;
      const controller = createRequestController();
      setLoadingContacts(true);
      try {
        const result = await browseMigrationSource({ signal: controller.signal, payload: {
            source_url: credentials.source_url,
            source_username: credentials.source_username,
            source_password: credentials.source_password,
            source_provider: credentials.source_provider,
            source_profile_id: credentials.source_profile_id,
            resource_type: "contacts",
          } });
        if (controller.signal.aborted) return;
        if (result.ok === false) {
          throw new Error(
            result.errorCode && !result.networkError
              ? translateApiError(result.errorCode)
              : t("fileBrowser.errors.loadContacts"),
          );
        }
        const data = result.data;
        if (data.success) {
          const items = sortEntries(data.items || []);
          setContacts(items);
          setSelectedContacts((prev) => {
            const next = { ...prev };
            for (const c of items) {
              if (next[c.path] === undefined) next[c.path] = true;
            }
            return next;
          });
        }
      } catch (err) {
        if (controller.signal.aborted || isAbortError(err)) return;
        logger.error("Failed to load contacts", err);
      } finally {
        releaseRequestController(controller);
        if (!controller.signal.aborted) setLoadingContacts(false);
      }
    },
    [
      createRequestController,
      credentials,
      releaseRequestController,
      t,
      translateApiError,
    ],
  );

  const effectiveActiveTab = useMemo(() => {
    if (effectiveJobType !== "migration") return "files";
    if (activeTab === "calendars" && !canSelectCalendars) return "files";
    if (activeTab === "contacts" && !canSelectContacts) return "files";
    return activeTab;
  }, [activeTab, canSelectCalendars, canSelectContacts, effectiveJobType]);

  useEffect(() => {
    const timer = setTimeout(() => {
      if (canSelectCalendars && !hasFetchedCalendarsRef.current) {
        hasFetchedCalendarsRef.current = true;
        void fetchCalendars();
      } else if (!supportsCalendars) {
        setSelectedCalendars({});
      }
      if (canSelectContacts && !hasFetchedContactsRef.current) {
        hasFetchedContactsRef.current = true;
        void fetchContacts();
      } else if (!supportsContacts) {
        setSelectedContacts({});
      }
    }, 0);
    return () => clearTimeout(timer);
  }, [canSelectCalendars, canSelectContacts, supportsCalendars, supportsContacts, fetchCalendars, fetchContacts]);

  const handleTabChange = (tab: "files" | "calendars" | "contacts") => {
    setActiveTab(tab);
    if (tab === "calendars") fetchCalendars();
    if (tab === "contacts") fetchContacts();
  };

  const handleTabListKeyDown = (event: React.KeyboardEvent<HTMLDivElement>) => {
    const tabs: Array<"files" | "calendars" | "contacts"> = ["files"];
    if (canSelectCalendars) tabs.push("calendars");
    if (canSelectContacts) tabs.push("contacts");
    const currentIndex = tabs.indexOf(effectiveActiveTab);
    if (event.key === "ArrowRight" || event.key === "ArrowLeft") {
      event.preventDefault();
      const direction = event.key === "ArrowRight" ? 1 : -1;
      const nextTab = tabs[(currentIndex + direction + tabs.length) % tabs.length];
      handleTabChange(nextTab);
      requestAnimationFrame(() => document.getElementById(`${nextTab}-tab`)?.focus());
    }
  };

  const loadMailFolders = useCallback(async () => {
    if (!isMailToMail) return;
    const controller = createRequestController();
    setLoadingMailFolders(true);
    setMailFoldersError(null);
    try {
      const result = await fetchMailFolderMapping({
        signal: controller.signal,
        payload: {
          source_url: credentials.source_url,
          source_username: credentials.source_username,
          source_password: credentials.source_password,
          source_provider: credentials.source_provider,
          source_profile_id: credentials.source_profile_id,
          target_url: credentials.target_url,
          target_username: credentials.target_username,
          target_password: credentials.target_password,
          target_provider: credentials.target_provider,
          target_profile_id: credentials.target_profile_id,
        },
      });
      if (controller.signal.aborted) return;
      if (result.ok === false || !result.data.success) {
        const errorCode = result.ok === false
          ? (!result.networkError ? result.errorCode : undefined)
          : result.data.error_code;
        setMailFoldersError(
          errorCode
            ? translateApiError(errorCode)
            : t("fileBrowser.mailMapping.loadError"),
        );
        return;
      }
      const srcFolders = result.data.source_folders || [];
      const tgtFolders = result.data.target_folders || [];
      const defaultMap = result.data.default_mapping || {};
      const defaultSel = new Set(result.data.default_selected || []);
      const nextSelected: Record<string, boolean> = {};
      for (const f of srcFolders) {
        if (!f.no_select) {
          nextSelected[f.path] = defaultSel.has(f.path);
        }
      }
      setMailSourceFolders(srcFolders);
      setMailTargetFolders(tgtFolders);
      setMailFolderMapping(defaultMap);
      setMailSelectedFolders(nextSelected);
    } catch (err) {
      if (controller.signal.aborted || isAbortError(err)) return;
      logger.error("Failed to load mail folders", err);
      setMailFoldersError(t("fileBrowser.mailMapping.loadError"));
    } finally {
      releaseRequestController(controller);
      if (!controller.signal.aborted) setLoadingMailFolders(false);
    }
  }, [
    createRequestController,
    credentials,
    isMailToMail,
    releaseRequestController,
    t,
    translateApiError,
  ]);

  useEffect(() => {
    if (!isMailToMail || hasFetchedMailFoldersRef.current) return;
    const timer = setTimeout(() => {
      if (hasFetchedMailFoldersRef.current) return;
      hasFetchedMailFoldersRef.current = true;
      void loadMailFolders();
    }, 0);
    return () => clearTimeout(timer);
  }, [isMailToMail, loadMailFolders]);

  const deselectAll = () => {
    sourceTree.clearSelection();
    setSelectedCalendars({});
    setSelectedContacts({});
    if (isMailToMail) {
      setMailSelectedFolders({});
    }
  };

  const handleStartMigration = async () => {
    const calendarsToMigrate = canSelectCalendars
      ? Object.keys(selectedCalendars).filter((p) => selectedCalendars[p])
      : [];
    const contactsToMigrate = canSelectContacts
      ? Object.keys(selectedContacts).filter((p) => selectedContacts[p])
      : [];

    const existingSyncId = pendingSync?.configurationKey === syncConfigurationKey
      ? pendingSync.id
      : null;

    const built = buildJobRequest(
      effectiveJobType,
      {
        paths: pathsToMigrate,
        syncPaths: syncSelectedPaths,
        backupPaths: backupSelectedPaths,
        calendars: calendarsToMigrate,
        contacts: contactsToMigrate,
      },
      {
        credentials,
        targetDir,
        conflictStrategy,
        threads,
        bandwidthLimit,
        enableScheduling,
        scheduledTime,
        direction,
        intervalMinutes,
        deletePropagation,
        existingSyncId,
        backupAvailable,
        backupCronExpression,
        backupTimezone,
        backupRetentionCount,
        backupEncryption,
        mailFolderMapping: isMailToMail ? mailFolderMapping : undefined,
      },
    );

    if (!("request" in built)) {
      setError(t(built.messageKey));
      if (built.messageKey === INCOMPLETE_ENCRYPTION) setIncompleteEncryptionAttempts((attempts) => attempts + 1);
      return;
    }

    setStarting(true);
    setError(null);
    const controller = createRequestController();

    try {
      const result = await submitJob(built.request, {
        signal: controller.signal,
      });

      if (!("failure" in result)) {
        if (result.jobType === "sync") setPendingSync(null);
        if (result.jobType === "backup") {
          onStartSuccess(result.id, false, true);
        } else {
          onStartSuccess(result.id, result.jobType === "sync");
        }
        return;
      }

      if (result.pendingSyncId) {
        setPendingSync({ id: result.pendingSyncId, configurationKey: syncConfigurationKey });
      }

      if (result.failure.kind === "aborted") return;
      if (result.failure.kind === "network") {
        setError(t("fileBrowser.errors.networkError"));
        return;
      }

      setError(
        result.failure.errorCode
          ? translateApiError(result.failure.errorCode)
          : t(result.failure.fallbackKey),
      );
    } finally {
      releaseRequestController(controller);
      if (!controller.signal.aborted) setStarting(false);
    }
  };

  return (
    <div className="w-full max-w-5xl mx-auto py-2 text-left space-y-6">
      {/* Wizard header */}
      <div className="flex items-center justify-between border-b border-[var(--color-border)]/50 pb-4">
        {onBack ? (
          <Button type="button" onClick={onBack}>
            <ArrowLeft className="w-4 h-4" />
            <span>{t("common.back")}</span>
          </Button>
        ) : (
          <span />
        )}
        <h1 className="font-display text-xl font-semibold leading-none text-[var(--color-text-primary)]">
          {t("fileBrowser.wizardStep")}
        </h1>
      </div>

      {/* Source & Target Connection Cards Grid */}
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
              {t("fileBrowser.itemCount", { count: pathsToMigrate.length })}
            </span>
          </div>

          <div className="space-y-2">
            <div className="font-extrabold text-sm text-[var(--color-text-primary)] capitalize flex items-center gap-2">
              <span>{credentials.source_provider || t("common.unspecified")}</span>
            </div>
            <div className="text-xs text-[var(--color-text-muted)] break-all leading-normal">
              {credentials.source_url || t("migrations.oauth")}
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
            {!isImmichTarget && !isMailTarget && (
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
              {credentials.target_provider || t("common.unspecified")}
            </div>
            <div className="text-xs text-[var(--color-text-muted)] break-all leading-normal">
              {credentials.target_url || t("migrations.oauth")}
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

      {/* Settings Strip */}
      <Card padding={0}>
        {/* Mode selector (left) + start button (right) */}
        <div className="flex flex-col justify-between gap-3 border-b border-[var(--color-border-light)] px-5 py-3 sm:flex-row sm:items-center sm:px-6">
          {/* Job Mode Selector */}
          <div className="w-full text-xs sm:w-auto">
            <div className="flex border-b border-[var(--color-border-light)]">
              <button
                type="button"
                onClick={() => setJobType("migration")}
                className={`px-3 py-2 text-sm font-medium transition-colors ${
                  effectiveJobType === "migration"
                    ? "border-b-2 border-[var(--color-text-primary)] text-[var(--color-text-primary)]"
                    : "text-[var(--color-text-secondary)] hover:text-[var(--color-text-primary)]"
                }`}
              >
                {t("sync.modeMigration")}
              </button>
              {!hasImmichEndpoint && !hasMailEndpoint && (
                <button
                  type="button"
                  onClick={() => setJobType("sync")}
                  className={`px-3 py-2 text-sm font-medium transition-colors ${
                    effectiveJobType === "sync"
                      ? "border-b-2 border-[var(--color-text-primary)] text-[var(--color-text-primary)]"
                      : "text-[var(--color-text-secondary)] hover:text-[var(--color-text-primary)]"
                  }`}
                >
                  {t("sync.modeSync")}
                </button>
              )}
              {backupAvailable && (
                <button
                  type="button"
                  onClick={() => setJobType("backup")}
                  className={`px-3 py-2 text-sm font-medium transition-colors ${
                    effectiveJobType === "backup"
                      ? "border-b-2 border-[var(--color-text-primary)] text-[var(--color-text-primary)]"
                      : "text-[var(--color-text-secondary)] hover:text-[var(--color-text-primary)]"
                  }`}
                >
                  {t("backup.mode")}
                </button>
              )}
            </div>
          </div>

          {/* Sticky start button */}
          <Button
            variant="primary"
            loading={starting}
            disabled={starting}
            onClick={handleStartMigration}
            className="w-full shrink-0 whitespace-nowrap sm:w-auto"
          >
            {starting ? (
              <span>{t("fileBrowser.indexing")}</span>
            ) : (
              <>
                <Play className="w-4 h-4 fill-current stroke-[2.5]" />
                <span>{effectiveJobType === "backup" ? t("backup.create") : t("fileBrowser.startTransfer")}</span>
              </>
            )}
          </Button>
        </div>

        {/* Settings body */}
        <div className="p-5 sm:p-6 space-y-4">
          {effectiveJobType === "migration" && isMailExport && (
            <Banner
              status="info"
              title={t("fileBrowser.mailExportStateNoticeTitle")}
              description={t(
                backupAvailable
                  ? "fileBrowser.mailExportStateNoticeDescription"
                  : "fileBrowser.mailExportStateNoticeNoBackupDescription",
              )}
            />
          )}
          {effectiveJobType === "migration" && providerLimitEstimate && (
            <Banner
              status="info"
              title={t("fileBrowser.providerLimitTitle")}
              description={
                providerLimitEstimate.estimatedDays !== null
                  ? t(
                      providerLimitEstimate.direction === "upload"
                        ? "fileBrowser.providerLimitUploadEstimate"
                        : "fileBrowser.providerLimitDownloadEstimate",
                      {
                        provider: providerLimitEstimate.limitingProvider,
                        limitMB: formatNumber(providerLimitEstimate.limitMBPerDay),
                        days: providerLimitEstimate.estimatedDays,
                      },
                    )
                  : t(
                      providerLimitEstimate.direction === "upload"
                        ? "fileBrowser.providerLimitUploadNotice"
                        : "fileBrowser.providerLimitDownloadNotice",
                      {
                        provider: providerLimitEstimate.limitingProvider,
                        limitMB: formatNumber(providerLimitEstimate.limitMBPerDay),
                      },
                    )
              }
            />
          )}
          {effectiveJobType === "backup" && providerLimitEstimate && (
            <Banner
              status="info"
              title={t("fileBrowser.providerLimitTitle")}
              description={
                providerLimitEstimate.estimatedDays !== null
                  ? t("fileBrowser.backupProviderLimitDownloadEstimate", {
                      provider: providerLimitEstimate.limitingProvider,
                      limitMB: formatNumber(providerLimitEstimate.limitMBPerDay),
                      days: providerLimitEstimate.estimatedDays,
                    })
                  : t("fileBrowser.backupProviderLimitDownloadNotice", {
                      provider: providerLimitEstimate.limitingProvider,
                      limitMB: formatNumber(providerLimitEstimate.limitMBPerDay),
                    })
              }
            />
          )}
          {effectiveJobType === "backup" ? (
            <BackupOptionsForm
              cronExpression={backupCronExpression}
              setCronExpression={setBackupCronExpression}
              timezone={backupTimezone}
              setTimezone={setBackupTimezone}
              retentionCount={backupRetentionCount}
              setRetentionCount={setBackupRetentionCount}
              threads={threads}
              setThreads={setThreads}
              error={error}
              isMailBackup={isMailSource}
              encryption={
                <BackupEncryptionFields
                  value={backupEncryption}
                  onChange={setBackupEncryption}
                  failedAttempts={incompleteEncryptionAttempts}
                  disabled={starting}
                  isMailBackup={isMailSource}
                />
              }
            />
          ) : (
            <SyncOptionsForm
              effectiveJobType={effectiveJobType}
              direction={direction}
              setDirection={setDirection}
              intervalMinutes={intervalMinutes}
              setIntervalMinutes={setIntervalMinutes}
              deletePropagation={deletePropagation}
              setDeletePropagation={setDeletePropagation}
              conflictStrategy={conflictStrategy}
              setConflictStrategy={setConflictStrategy}
              threads={threads}
              setThreads={setThreads}
              bandwidthLimit={bandwidthLimit}
              setBandwidthLimit={setBandwidthLimit}
              enableScheduling={enableScheduling}
              setEnableScheduling={setEnableScheduling}
              scheduledTime={scheduledTime}
              setScheduledTime={setScheduledTime}
              minScheduledTime={minScheduledTime}
              isImmichTarget={isImmichTarget}
              isMailTarget={isMailTarget}
              isMailExport={isMailExport}
              hideTargetDirConfig={isMailTarget}
              targetDir={targetDir}
              openTargetBrowser={targetPicker.open}
              error={error}
            />
          )}
        </div>
      </Card>

      {/* Ledger Browser Tree Card — full width */}
      <Card padding={5}>
        <div className="flex flex-col">
        {/* Tab Switcher */}
        <div className="flex items-center justify-between border-b border-[var(--color-border-light)] pb-4 mb-4 gap-4">
          <div role="tablist" aria-label={t("fileBrowser.title")} onKeyDown={handleTabListKeyDown} className="flex bg-[var(--color-bg-tertiary)]/80 border border-[var(--color-border)]/20 p-1 rounded-lg flex-grow max-w-md">
            <button
              id="files-tab"
              type="button"
              role="tab"
              aria-selected={effectiveActiveTab === "files"}
              aria-controls={sourcePanelId}
              tabIndex={effectiveActiveTab === "files" ? 0 : -1}
              onClick={() => handleTabChange("files")}
              className={`flex-1 py-2 px-3 rounded-xl text-center text-[11px] font-bold uppercase tracking-wider transition-all duration-300 cursor-pointer focus:outline-none ${
                effectiveActiveTab === "files"
                  ? "bg-[var(--color-bg-inverse)] text-[var(--color-text-inverse)]"
                  : "text-[var(--color-text-muted)] hover:text-[var(--color-text-primary)]"
              }`}
            >
              {isMailSource ? t("fileBrowser.mailFolders") : t("fileBrowser.files")} ({pathsToMigrate.length})
            </button>
            {canSelectCalendars && (
              <button
                id="calendars-tab"
                type="button"
                role="tab"
                aria-selected={effectiveActiveTab === "calendars"}
                aria-controls={calendarsPanelId}
                tabIndex={effectiveActiveTab === "calendars" ? 0 : -1}
                onClick={() => handleTabChange("calendars")}
                className={`flex-1 py-2 px-3 rounded-xl text-center text-[11px] font-bold uppercase tracking-wider transition-all duration-300 cursor-pointer focus:outline-none ${
                  effectiveActiveTab === "calendars"
                    ? "bg-[var(--color-bg-inverse)] text-[var(--color-text-inverse)]"
                    : "text-[var(--color-text-muted)] hover:text-[var(--color-text-primary)]"
                }`}
              >
                {t("fileBrowser.calendars")} (
                {Object.values(selectedCalendars).filter(Boolean).length})
              </button>
            )}
            {canSelectContacts && (
              <button
                id="contacts-tab"
                type="button"
                role="tab"
                aria-selected={effectiveActiveTab === "contacts"}
                aria-controls={contactsPanelId}
                tabIndex={effectiveActiveTab === "contacts" ? 0 : -1}
                onClick={() => handleTabChange("contacts")}
                className={`flex-1 py-2 px-3 rounded-xl text-center text-[11px] font-bold uppercase tracking-wider transition-all duration-300 cursor-pointer focus:outline-none ${
                  effectiveActiveTab === "contacts"
                    ? "bg-[var(--color-bg-inverse)] text-[var(--color-text-inverse)]"
                    : "text-[var(--color-text-muted)] hover:text-[var(--color-text-primary)]"
                }`}
              >
                {t("fileBrowser.contacts")} (
                {Object.values(selectedContacts).filter(Boolean).length})
              </button>
            )}
          </div>

          <div className="flex items-center gap-2 shrink-0">
            <Button
              variant="secondary"
              size="sm"
              onClick={deselectAll}
              title={t("common.deselectAll")}
            >
              <X className="w-4 h-4" />
              <span>{t("common.deselectAll")}</span>
            </Button>

            {(() => {
              const isRefreshing =
                effectiveActiveTab === "files"
                  ? (isMailToMail ? loadingMailFolders : !!sourceTree.loading["/"])
                  : effectiveActiveTab === "calendars"
                    ? loadingCalendars
                    : loadingContacts;

              const handleRefresh = () => {
                if (effectiveActiveTab === "files") {
                  if (isMailToMail) {
                    void loadMailFolders();
                  } else {
                    void sourceTree.refresh();
                  }
                } else if (effectiveActiveTab === "calendars") {
                  void fetchCalendars(true);
                } else {
                  void fetchContacts(true);
                }
              };

              return (
                <Button
                  variant="icon"
                  size="sm"
                  onClick={handleRefresh}
                  disabled={isRefreshing}
                  ariaLabel={t("common.refresh")}
                >
                  <RefreshCw
                    className={`w-4 h-4 ${isRefreshing ? "animate-spin" : ""}`}
                  />
                </Button>
              );
            })()}
          </div>
        </div>

        <div
          id={effectiveActiveTab === "files" ? sourcePanelId : effectiveActiveTab === "calendars" ? calendarsPanelId : contactsPanelId}
          role="tabpanel"
          aria-labelledby={`${effectiveActiveTab}-tab`}
          tabIndex={0}
          className="flex-grow overflow-y-auto rounded-lg"
        >
          {effectiveActiveTab === "files" && (
            isMailToMail ? (
              <MailFolderMappingPanel
                sourceFolders={mailSourceFolders}
                targetFolders={mailTargetFolders}
                selectedFolders={mailSelectedFolders}
                mapping={mailFolderMapping}
                loading={loadingMailFolders}
                error={mailFoldersError}
                onToggleFolder={(path) =>
                  setMailSelectedFolders((prev) => ({ ...prev, [path]: !prev[path] }))
                }
                onChangeMapping={(sourcePath, targetPath) =>
                  setMailFolderMapping((prev) => ({ ...prev, [sourcePath]: targetPath }))
                }
                onRetry={() => void loadMailFolders()}
              />
            ) : (
              <SourceTree tree={sourceTree} />
            )
          )}

          {effectiveActiveTab === "calendars" &&
            (loadingCalendars ? (
              <div className="flex flex-col items-center justify-center py-24 text-[var(--color-text-muted)] gap-3">
                <RefreshCw className="w-8 h-8 text-[var(--color-text-primary)] animate-spin" />
                <p className="text-xs italic">
                  {t("fileBrowser.loadingCalendars")}
                </p>
              </div>
            ) : calendars.length > 0 ? (
              <div className="space-y-2">
                {calendars.map((cal) => (
                  <button
                    type="button"
                    key={cal.path}
                    aria-pressed={!!selectedCalendars[cal.path]}
                    aria-label={`${t("common.select")} ${cal.name}`}
                    className={`flex w-full items-center gap-3.5 py-3 px-4 border rounded-lg cursor-pointer transition-colors duration-200 text-left ${
                      selectedCalendars[cal.path]
                        ? "bg-[var(--color-bg-tertiary)] border-[var(--color-text-primary)] font-semibold"
                        : "bg-[var(--color-bg-secondary)]/50 border-[var(--color-border)] hover:bg-[var(--color-bg-tertiary)]/50 hover:border-[var(--color-border)]"
                    }`}
                    onClick={() =>
                      setSelectedCalendars((prev) => ({
                        ...prev,
                        [cal.path]: !prev[cal.path],
                      }))
                    }
                  >
                    <span className="flex items-center justify-center" aria-hidden="true">
                      <div
                        className={`w-5 h-5 border rounded-lg flex items-center justify-center transition-all duration-200 ${
                          selectedCalendars[cal.path]
                            ? "bg-[var(--color-bg-inverse)] text-[var(--color-text-inverse)] border-transparent"
                            : "bg-[var(--color-bg-secondary)] border-[var(--color-border)]"
                        }`}
                      >
                        {selectedCalendars[cal.path] && (
                          <Check className="w-3.5 h-3.5 text-[var(--color-text-inverse)] stroke-[3.5]" />
                        )}
                      </div>
                    </span>
                    <Calendar className="w-5 h-5 text-[var(--color-text-primary)]" />
                    <span className="text-[12px] text-[var(--color-text-secondary)] flex-grow text-left">
                      {cal.name}
                    </span>
                  </button>
                ))}
              </div>
            ) : (
              <div className="flex flex-col items-center justify-center py-24 text-[var(--color-text-muted)] gap-2">
                <Calendar className="w-10 h-10 text-[var(--color-text-muted)]" />
                <p className="text-xs italic">
                  {t("fileBrowser.noCalendars")}
                </p>
              </div>
            ))}

          {effectiveActiveTab === "contacts" &&
            (loadingContacts ? (
              <div className="flex flex-col items-center justify-center py-24 text-[var(--color-text-muted)] gap-3">
                <RefreshCw className="w-8 h-8 text-[var(--color-text-primary)] animate-spin" />
                <p className="text-[10px] italic">
                  {t("fileBrowser.loadingContacts")}
                </p>
              </div>
            ) : contacts.length > 0 ? (
              <div className="space-y-2">
                {contacts.map((addr) => (
                  <button
                    type="button"
                    key={addr.path}
                    aria-pressed={!!selectedContacts[addr.path]}
                    aria-label={`${t("common.select")} ${addr.name}`}
                    className={`flex w-full items-center gap-3.5 py-3 px-4 border rounded-lg cursor-pointer transition-colors duration-200 text-left ${
                      selectedContacts[addr.path]
                        ? "bg-[var(--color-bg-tertiary)] border-[var(--color-text-primary)] font-semibold"
                        : "bg-[var(--color-bg-secondary)]/50 border-[var(--color-border)] hover:bg-[var(--color-bg-tertiary)]/50 hover:border-[var(--color-border)]"
                    }`}
                    onClick={() =>
                      setSelectedContacts((prev) => ({
                        ...prev,
                        [addr.path]: !prev[addr.path],
                      }))
                    }
                  >
                    <span className="flex items-center justify-center" aria-hidden="true">
                      <div
                        className={`w-5 h-5 border rounded-lg flex items-center justify-center transition-all duration-200 ${
                          selectedContacts[addr.path]
                            ? "bg-[var(--color-bg-inverse)] text-[var(--color-text-inverse)] border-transparent"
                            : "bg-[var(--color-bg-secondary)] border-[var(--color-border)]"
                        }`}
                      >
                        {selectedContacts[addr.path] && (
                          <Check className="w-3.5 h-3.5 text-[var(--color-text-inverse)] stroke-[3.5]" />
                        )}
                      </div>
                    </span>
                    <BookOpen className="w-5 h-5 text-[var(--color-text-primary)]" />
                    <span className="text-[12px] text-[var(--color-text-secondary)] flex-grow text-left">
                      {addr.name}
                    </span>
                  </button>
                ))}
              </div>
            ) : (
              <div className="flex flex-col items-center justify-center py-24 text-[var(--color-text-muted)] gap-2">
                <BookOpen className="w-10 h-10 text-[var(--color-text-muted)]" />
                <p className="text-xs italic">
                  {t("fileBrowser.noContacts")}
                </p>
              </div>
            ))}
        </div>
        </div>
      </Card>

      {/* Target Directory Browser Modal.
          Immich targets are library-only (targetDir fixed to "/"), so this modal
          is unreachable for them — the open button is also guarded by
          !isImmichTarget. This second guard is defense-in-depth: keep it so the
          modal can never render an album/library picker for Immich. */}
      {targetPicker.isOpen && !isImmichTarget && <TargetFolderDialog picker={targetPicker} />}
    </div>
  );
};
