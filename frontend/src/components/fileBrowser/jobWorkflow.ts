import { isMailProvider, type MigrationConfig } from '../../types';
import type { ApiJsonResult } from '../../utils/apiClient';
import { createBackup } from '../../api/backups';
import { startMigration } from '../../api/migrations';
import { createSync, startSync } from '../../api/sync';
import { isBackupEncryptionComplete, type BackupEncryption } from '../../utils/passphrase';

export type JobType = 'migration' | 'sync' | 'backup';

export interface JobSelection {
  paths: string[];
  syncPaths: string[];
  backupPaths: string[];
  calendars: string[];
  contacts: string[];
}

export interface JobOptions {
  credentials: MigrationConfig;
  targetDir: string;
  conflictStrategy: string;
  threads: number;
  bandwidthLimit: number;
  enableScheduling: boolean;
  scheduledTime: string;
  direction: 'one_way' | 'two_way';
  intervalMinutes: number;
  deletePropagation: boolean;
  existingSyncId: string | null;
  backupAvailable: boolean;
  backupCronExpression: string;
  backupTimezone: string;
  backupRetentionCount: number;
  backupEncryption: BackupEncryption;
  mailFolderMapping?: Record<string, string>;
}

export type JobRequest =
  | { jobType: 'migration'; payload: Record<string, unknown> }
  | { jobType: 'sync'; existingSyncId: string | null; payload: Record<string, unknown> }
  | { jobType: 'backup'; payload: Record<string, unknown> };

export type BuildJobRequestResult =
  | { ok: true; request: JobRequest }
  | { ok: false; messageKey: string };

/** The message of a backup whose passphrase or acknowledgement is missing. */
export const INCOMPLETE_ENCRYPTION = 'backup.encryptionIncomplete';

export function buildJobRequest(
  jobType: JobType,
  selection: JobSelection,
  options: JobOptions,
  now: Date = new Date(),
): BuildJobRequestResult {
  const calendars = jobType === 'migration' ? selection.calendars : [];
  const contacts = jobType === 'migration' ? selection.contacts : [];
  const primaryPaths = jobType === 'backup' ? selection.backupPaths : selection.paths;

  if (primaryPaths.length === 0 && calendars.length === 0 && contacts.length === 0) {
    return { ok: false, messageKey: 'fileBrowser.errors.selectOne' };
  }

  if (jobType === 'backup') {
    if (
      !options.backupAvailable ||
      options.backupRetentionCount < 1 ||
      options.backupRetentionCount > 365 ||
      options.threads < 1 ||
      options.threads > 16
    ) {
      return { ok: false, messageKey: 'backup.invalidOptions' };
    }
    const encryption = options.backupEncryption;
    if (!isBackupEncryptionComplete(encryption)) {
      return { ok: false, messageKey: INCOMPLETE_ENCRYPTION };
    }
    const mailSource = isMailProvider(options.credentials.source_provider);
    return {
      ok: true,
      request: {
        jobType: 'backup',
        payload: {
          source_profile_id: options.credentials.source_profile_id,
          target_profile_id: options.credentials.target_profile_id,
          ...(mailSource ? { resource_type: 'mails' } : {}),
          selected_paths: selection.backupPaths,
          target_dir: options.targetDir,
          cron_expression: options.backupCronExpression,
          timezone: options.backupTimezone,
          retention_count: options.backupRetentionCount,
          threads: options.threads,
          ...(encryption.enabled
            ? { passphrase: encryption.passphrase, passphrase_loss_acknowledged: true }
            : { unencrypted: true }),
        },
      },
    };
  }

  if (jobType === 'sync') {
    if (selection.paths.length === 0) {
      return { ok: false, messageKey: 'fileBrowser.errors.selectOne' };
    }
    return {
      ok: true,
      request: {
        jobType: 'sync',
        existingSyncId: options.existingSyncId,
        payload: {
          source_profile_id: options.credentials.source_profile_id,
          target_profile_id: options.credentials.target_profile_id,
          source_url: options.credentials.source_url,
          source_username: options.credentials.source_username,
          source_password: options.credentials.source_password,
          source_refresh_token: options.credentials.source_refresh_token,
          target_url: options.credentials.target_url,
          target_username: options.credentials.target_username,
          target_password: options.credentials.target_password,
          target_refresh_token: options.credentials.target_refresh_token,
          source_provider: options.credentials.source_provider,
          target_provider: options.credentials.target_provider,
          direction: options.direction,
          conflict_strategy: options.conflictStrategy,
          delete_propagation: options.deletePropagation,
          interval_minutes: options.intervalMinutes,
          threads: options.threads,
          bandwidth_limit_mbps: options.bandwidthLimit,
          target_dir: options.targetDir,
          selected_paths: selection.syncPaths,
        },
      },
    };
  }

  let scheduledTimeISO: string | undefined;
  if (options.enableScheduling) {
    if (!options.scheduledTime) {
      return { ok: false, messageKey: 'fileBrowser.errors.scheduleTimeRequired' };
    }
    const scheduledDate = new Date(options.scheduledTime);
    if (Number.isNaN(scheduledDate.getTime())) {
      return { ok: false, messageKey: 'fileBrowser.errors.invalidScheduledTime' };
    }
    if (scheduledDate <= now) {
      return { ok: false, messageKey: 'fileBrowser.errors.futureTime' };
    }
    scheduledTimeISO = scheduledDate.toISOString();
  }

  const mailSource = isMailProvider(options.credentials.source_provider);
  const mailFolderMapping = mailSource && options.mailFolderMapping && Object.keys(options.mailFolderMapping).length > 0
    ? options.mailFolderMapping
    : undefined;
  const payload: Record<string, unknown> = {
    ...options.credentials,
    conflict_strategy: mailSource ? 'SKIP' : options.conflictStrategy,
    paths: mailSource ? [] : selection.paths,
    ...(mailSource ? { mails: selection.paths } : {}),
    ...(mailFolderMapping ? { mail_folder_mapping: mailFolderMapping } : {}),
    calendars: mailSource ? [] : calendars,
    contacts: mailSource ? [] : contacts,
    target_dir: options.targetDir,
    threads: options.threads,
    bandwidth_limit_mbps: options.bandwidthLimit,
  };
  if (scheduledTimeISO) {
    payload.scheduled_time = scheduledTimeISO;
  }

  return {
    ok: true,
    request: {
      jobType: 'migration',
      payload,
    },
  };
}

export interface SubmitJobContext {
  signal?: AbortSignal;
}

export type JobSubmitFailure =
  | { kind: 'aborted' }
  | { kind: 'api'; errorCode?: string; fallbackKey: string }
  | { kind: 'network' };

export type SubmitJobResult =
  | { ok: true; id: string; jobType: JobType }
  | { ok: false; failure: JobSubmitFailure; pendingSyncId?: string };

function apiFailure(errorCode: string | undefined, fallbackKey: string, pendingSyncId?: string): SubmitJobResult {
  return {
    ok: false,
    failure: { kind: 'api', errorCode, fallbackKey },
    ...(pendingSyncId ? { pendingSyncId } : {}),
  };
}

function requestFailure<T>(
  result: ApiJsonResult<T>,
  signal: AbortSignal | undefined,
  fallbackKey: string,
  pendingSyncId?: string,
): SubmitJobResult | null {
  if (signal?.aborted) return { ok: false, failure: { kind: 'aborted' } };
  if (result.ok === false) {
    return result.networkError
      ? { ok: false, failure: { kind: 'network' } }
      : apiFailure(result.errorCode, fallbackKey, pendingSyncId);
  }
  return null;
}

export async function submitJob(request: JobRequest, context: SubmitJobContext = {}): Promise<SubmitJobResult> {
  const { signal } = context;

  if (request.jobType === 'backup') {
    const result = await createBackup({ signal, payload: request.payload });
    const failed = requestFailure(result, signal, 'backup.createFailed');
    if (failed) return failed;
    if (result.ok === false) return apiFailure(result.errorCode, 'backup.createFailed');
    return result.data?.id
      ? { ok: true, id: result.data.id, jobType: 'backup' }
      : apiFailure(undefined, 'backup.createFailed');
  }

  if (request.jobType === 'sync') {
    let syncId = request.existingSyncId;
    if (!syncId) {
      const result = await createSync({ signal, payload: request.payload });
      const failed = requestFailure(result, signal, 'sync.createFailed');
      if (failed) return failed;
      if (result.ok === false) return apiFailure(result.errorCode, 'sync.createFailed');
      if (result.data?.success === false) return apiFailure(result.data.error_code, 'sync.createFailed');
      if (!result.data?.id) return apiFailure(undefined, 'sync.createFailed');
      syncId = result.data.id;
    }

    const startResult = await startSync({ syncId, signal });
    const startFailed = requestFailure(startResult, signal, 'sync.startFailed', syncId);
    if (startFailed) return startFailed;
    return { ok: true, id: syncId, jobType: 'sync' };
  }

  const result = await startMigration({ payload: request.payload, signal });
  const failed = requestFailure(result, signal, 'fileBrowser.errors.startFailed');
  if (failed) return failed;
  if (result.ok === false) return apiFailure(result.errorCode, 'fileBrowser.errors.startFailed');
  if (result.data?.success && result.data?.migration_id) {
    return { ok: true, id: result.data.migration_id, jobType: 'migration' };
  }
  return apiFailure(result.data?.error_code, 'fileBrowser.errors.startError');
}
