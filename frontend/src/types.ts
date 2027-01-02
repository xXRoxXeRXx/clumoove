export interface CloudFile {
  path: string;
  name: string;
  size: number;
  is_dir: boolean;
  hash: string;
  last_modified: string;
  metadata?: { custom_props?: Record<string, string> };
}

export type Provider =
  | 'nextcloud'
  | 'opencloud'
  | 'seafile'
  | 'dropbox'
  | 'webdav'
  | 'magentacloud'
  | 'koofr'
  | 'google'
  | 'onedrive'
  | 'sharepoint'
  | 'hidrive'
  | 'smb'
  | 's3'
  | 'sftp'
  | 'ftp'
  | 'local'
  | 'immich'
  | 'mega'
  | 'box'
  | 'imap'
  | 'gmail'
  | 'outlook';


export type ProviderId = Provider;

export const OAUTH_PROVIDERS = ['dropbox', 'google', 'gmail', 'onedrive', 'sharepoint', 'outlook', 'hidrive', 'box'] as const satisfies readonly Provider[];

export const MAIL_PROVIDERS = ['imap', 'gmail', 'outlook'] as const satisfies readonly Provider[];

export function isMailProvider(provider: string): provider is (typeof MAIL_PROVIDERS)[number] {
  return (MAIL_PROVIDERS as readonly string[]).includes(provider);
}

export function isMailExportTargetProvider(provider: string): boolean {
  return (RESTORE_TARGET_PROVIDERS as readonly string[]).includes(provider);
}

export function isMailMigrationTargetProvider(provider: string): boolean {
  return isMailProvider(provider) || isMailExportTargetProvider(provider);
}

export const RESTORE_TARGET_PROVIDERS = [
  'nextcloud',
  'opencloud',
  'webdav',
  'dropbox',
  'google',
  'onedrive',
  'sharepoint',
  'hidrive',
  'box',
  's3',
  'smb',
  'sftp',
  'ftp',
  'magentacloud',
  'koofr',
  'seafile',
  'mega',
  'local',
] as const satisfies readonly Exclude<Provider, 'immich' | 'imap' | 'gmail' | 'outlook'>[];

export function isOAuthProvider(provider: string): provider is (typeof OAUTH_PROVIDERS)[number] {
  return (OAUTH_PROVIDERS as readonly string[]).includes(provider);
}

export function isOAuthConnection(provider: string, url?: string): boolean {
  if (!isOAuthProvider(provider)) return false;
  if (provider === 'gmail') {
    return (url ?? '').trim().toLowerCase() === 'oauth://gmail';
  }
  return true;
}

export interface MigrationConfig {
  source_url: string;
  source_username: string;
  source_password: string;
  source_refresh_token: string;
  source_token_expires_in: number;
  target_url: string;
  target_username: string;
  target_password: string;
  target_refresh_token: string;
  target_token_expires_in: number;
  source_provider: Provider;
  target_provider: Provider;
  source_profile_id?: string;
  target_profile_id?: string;
  source_oauth_scopes?: string[];
}

export type UserRole = 'USER' | 'ADMIN';

export type JobStatus =
  | 'PENDING'
  | 'SCHEDULED'
  | 'INDEXING'
  | 'RUNNING'
  | 'VERIFYING'
  | 'PAUSED'
  | 'PAUSED_CONNECTION_LOSS'
  | 'WAITING_RATE_LIMIT'
  | 'COMPLETED'
  | 'COMPLETED_WITH_ERRORS'
  | 'FAILED'
  | 'CANCELLED'
  | 'IDLE';

/** User actions the backend allows for a job in its current status. */
export type JobAction = 'start' | 'pause' | 'resume' | 'cancel' | 'edit_scope' | 'catch_up';

export interface User {
  id?: string;
  email?: string;
  display_name?: string;
  language?: 'de' | 'en';
  role?: UserRole | string;
  avatar?: string;
  totp_enabled?: boolean;
  /** The authenticator app no longer works; only backup codes are accepted. */
  totp_setup_required?: boolean;
  last_login_at?: string | null;
}

export interface Migration {
  id: string;
  status: JobStatus;
  allowed_actions?: JobAction[];
  source_provider: string;
  source_url: string | null;
  target_provider: string;
  target_url: string | null;
  target_dir?: string;
  source_profile_id?: string | null;
  target_profile_id?: string | null;
  selected_paths?: string[];
  selected_mails?: string[];
  catch_up_available_until?: string | null;
  processed_files: number;
  total_files: number;
  processed_bytes: number;
  live_bytes?: number;
  total_bytes: number;
  verified_files?: number;
  skipped_files?: number;
  failed_files?: number;
  resume_after?: string | null;
  created_at: string;
}

export interface SyncJob {
  id: string;
  status: JobStatus;
  allowed_actions?: JobAction[];
  threads?: number;
  bandwidth_limit_mbps?: number;
  direction: 'one_way' | 'two_way';
  interval_minutes: number;
  delete_propagation: boolean;
  conflict_strategy: 'OVERWRITE' | 'SKIP' | 'RENAME';
  source_provider: string;
  source_url: string | null;
  source_username?: string | null;
  target_provider: string;
  target_url: string | null;
  target_username?: string | null;
  target_dir?: string;
  source_profile_id?: string | null;
  target_profile_id?: string | null;
  selected_paths?: string[];
  total_files: number;
  total_bytes?: number;
  processed_files: number;
  processed_bytes?: number;
  live_bytes?: number;
  verified_files?: number;
  changed_files: number;
  deleted_files: number;
  failed_files: number;
  active_files?: string[];
  last_run_at: string | null;
  next_run_at?: string | null;
  last_run_status: string | null;
  error_message: string | null;
  created_at: string;
}
export interface BackupJob {
  id: string;
  status: string;
  resource_type?: string;
  allowed_actions?: JobAction[];
  /** Null if the server does not know the repository format of the backup. */
  encrypted: boolean | null;
  source_provider: string;
  source_url: string | null;
  target_provider: string;
  target_url: string | null;
  source_profile_id?: string | null;
  target_profile_id?: string | null;
  selected_paths: string[];
  target_dir: string;
  cron_expression: string;
  timezone: string;
  retention_count: number;
  threads: number;
  total_files: number;
  total_bytes: number;
  processed_files: number;
  processed_bytes: number;
  deduplicated_bytes: number;
  failed_files: number;
  last_run_at: string | null;
  last_run_status: string | null;
  error_code: string | null;
  resume_after?: string | null;
  /** When the target last received a copy of the catalog, from which another instance can restore. */
  catalog_copied_at?: string | null;
  /** Oldest backup points that the copy leaves out because it would become too large. */
  catalog_omitted_snapshots?: number;
  /** Taken over from another instance to restore from it. It never runs and never changes its target. */
  imported?: boolean;
  created_at: string;
}

export interface BackupRun {
  id: string;
  backup_job_id: string;
  generation: number;
  trigger: 'manual' | 'schedule' | 'catch_up' | string;
  scheduled_local_key?: string | null;
  state: string;
  total_files: number;
  total_bytes: number;
  processed_files: number;
  processed_bytes: number;
  deduplicated_bytes: number;
  failed_files: number;
  error_code?: string | null;
  resume_after?: string | null;
  started_at?: string | null;
  finished_at?: string | null;
  created_at: string;
}

