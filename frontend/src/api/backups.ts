import { apiFetch, apiJson, type ApiJsonResult } from '../utils/apiClient';
import type { MailFolder } from './migrations';

export type BackupRequest = { backupId: string };
export type BackupAction = 'run' | 'pause' | 'resume';
export type UpdateBackupPayload = {
  cron_expression: string;
  timezone: string;
  retention_count: number;
  threads: number;
};
export type BackupVerifyPayload = {
  mode: string;
  byte_budget?: number;
  confirm_full?: boolean;
};
export type CreateRestorePreviewPayload = {
  selected_paths: string[];
  target_root: string;
  mail_folder_mapping?: Record<string, string>;
  conflict_strategy: string;
  threads: number;
  bandwidth_mbps: number;
  target_profile_id?: string;
  target_provider?: string;
  target_url?: string;
  target_username?: string;
  target_password?: string;
  target_refresh_token?: string;
};

export type RestoreMailFoldersPayload = {
  selected_paths?: string[];
  target_profile_id?: string;
  target_provider?: string;
  target_url?: string;
  target_username?: string;
  target_password?: string;
  target_refresh_token?: string;
};

export type RestoreMailFoldersResponse = {
  success: boolean;
  error_code?: string;
  source_folders?: MailFolder[];
  target_folders?: MailFolder[];
  default_mapping?: Record<string, string>;
};

const jsonHeaders = { 'Content-Type': 'application/json' };
const url = ({ backupId }: BackupRequest, suffix = '') => `/api/backup/${encodeURIComponent(backupId)}${suffix}`;
const restoreUrl = (suffix = '') => `/api/restore${suffix}`;

export function getBackup<T>(request: BackupRequest & { signal?: AbortSignal }): Promise<ApiJsonResult<T>> {
  return apiJson<T>(url(request), request.signal ? { signal: request.signal } : undefined);
}

export function listBackupRuns<T>(request: BackupRequest): Promise<ApiJsonResult<T[]>> {
  return apiJson<T[]>(url(request, '/runs'));
}

export function controlBackup(request: BackupRequest & { action: BackupAction }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, `/${request.action}`), { method: 'POST' });
}

export function deleteBackup(request: BackupRequest): Promise<ApiJsonResult<void>> {
  return apiJson(url(request), { method: 'DELETE' });
}

export function backupStreamUrl(): string {
  return '/api/backup/stream';
}

export function createBackup(request: { payload: Record<string, unknown>; signal?: AbortSignal }): Promise<ApiJsonResult<{ id?: string }>> {
  return apiJson<{ id?: string }>('/api/backup', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
    signal: request.signal,
  });
}

export type FoundRepository = {
  repository_id: string;
  /** False without a catalog copy, as for unencrypted backups. */
  importable: boolean;
  copied_at?: string;
};
export type BackupLocation = { targetProfileId: string; targetDir: string };

const locationPayload = ({ targetProfileId, targetDir }: BackupLocation) => ({ target_profile_id: targetProfileId, target_dir: targetDir });

export function findBackupRepositories(request: BackupLocation): Promise<ApiJsonResult<FoundRepository[]>> {
  return apiJson<FoundRepository[]>('/api/backup/import/find', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(locationPayload(request)),
  });
}

export function importBackup(request: BackupLocation & { repositoryId: string; passphrase: string }): Promise<ApiJsonResult<{ id: string }>> {
  return apiJson<{ id: string }>('/api/backup/import', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify({ ...locationPayload(request), repository_id: request.repositoryId, passphrase: request.passphrase }),
  });
}

export function updateBackup<T>(request: BackupRequest & { payload: UpdateBackupPayload }): Promise<ApiJsonResult<T>> {
  return apiJson<T>(url(request), {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
  });
}

export function listBackupSnapshots<T>(request: BackupRequest): Promise<ApiJsonResult<T[]>> {
  return apiJson<T[]>(url(request, '/snapshots'));
}

export function listSnapshotItems<T>(request: BackupRequest & { snapshotId: string; path?: string }): Promise<ApiJsonResult<T[]>> {
  const query = request.path ? `?path=${encodeURIComponent(request.path)}` : '';
  return apiJson<T[]>(url(request, `/snapshots/${encodeURIComponent(request.snapshotId)}/items${query}`));
}

export type SnapshotSearchPayload = {
  subject?: string;
  sender?: string;
  from?: string;
  to?: string;
  limit?: number;
  offset?: number;
};

export type SnapshotSearchPage<T> = {
  items: T[];
  limit: number;
  offset: number;
  has_more: boolean;
};

export function searchSnapshotItems<T>(
  request: BackupRequest & { snapshotId: string; payload: SnapshotSearchPayload },
): Promise<ApiJsonResult<SnapshotSearchPage<T>>> {
  return apiJson<SnapshotSearchPage<T>>(
    url(request, `/snapshots/${encodeURIComponent(request.snapshotId)}/search`),
    {
      method: 'POST',
      headers: jsonHeaders,
      body: JSON.stringify(request.payload),
    },
  );
}

export function listBackupVerifies<T>(request: BackupRequest): Promise<ApiJsonResult<T[]>> {
  return apiJson<T[]>(url(request, '/verify'));
}

export function startBackupVerify(request: BackupRequest & { payload: BackupVerifyPayload }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/verify'), {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
  });
}

export function cancelBackupVerify(request: BackupRequest & { verifyId: string }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, `/verify/${encodeURIComponent(request.verifyId)}/cancel`), { method: 'POST' });
}

export function testBackupPassphrase(request: BackupRequest & { passphrase: string }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/passphrase/test'), {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify({ passphrase: request.passphrase }),
  });
}

export function changeBackupPassphrase(request: BackupRequest & { currentPassphrase: string; newPassphrase: string }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/passphrase'), {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify({ current_passphrase: request.currentPassphrase, new_passphrase: request.newPassphrase }),
  });
}

export type BackupConnectionRole = 'source' | 'target';

export function replaceBackupCredentials(request: BackupRequest & { role: BackupConnectionRole; profileId: string; accountConfirmed?: boolean }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/credentials'), {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify({ role: request.role, profile_id: request.profileId, ...(request.accountConfirmed && { account_confirmed: true }) }),
  });
}

export function listRestoreMailFolders(request: BackupRequest & { snapshotId: string; payload: RestoreMailFoldersPayload }): Promise<ApiJsonResult<RestoreMailFoldersResponse>> {
  return apiJson<RestoreMailFoldersResponse>(url(request, `/snapshots/${encodeURIComponent(request.snapshotId)}/restore/mail-folders`), {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
  });
}

export function createRestorePreview(request: BackupRequest & { snapshotId: string; payload: CreateRestorePreviewPayload }): Promise<ApiJsonResult<{ id: string }>> {
  return apiJson<{ id: string }>(url(request, `/snapshots/${encodeURIComponent(request.snapshotId)}/restore/previews`), {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
  });
}

export function listRestoreRuns<T>(): Promise<ApiJsonResult<T[]>> {
  return apiJson<T[]>(restoreUrl());
}

export function getRestorePreview<T>(request: { previewId: string }): Promise<ApiJsonResult<T>> {
  return apiJson<T>(restoreUrl(`/previews/${encodeURIComponent(request.previewId)}`));
}

export function consumeRestorePreview(request: { previewId: string; passphrase?: string }): Promise<ApiJsonResult<{ restore_run_id: string }>> {
  return apiJson<{ restore_run_id: string }>(restoreUrl(`/previews/${encodeURIComponent(request.previewId)}/consume`), {
    method: 'POST',
    ...(request.passphrase !== undefined && { headers: jsonHeaders, body: JSON.stringify({ passphrase: request.passphrase }) }),
  });
}

export function cancelRestorePreview(request: { previewId: string }): Promise<ApiJsonResult<void>> {
  return apiJson(restoreUrl(`/previews/${encodeURIComponent(request.previewId)}/cancel`), { method: 'POST' });
}

export function getRestoreRun<T>(request: { runId: string }): Promise<ApiJsonResult<T>> {
  return apiJson<T>(restoreUrl(`/runs/${encodeURIComponent(request.runId)}`));
}

export function listRestoreRunItems<T>(request: { runId: string }): Promise<ApiJsonResult<T[]>> {
  return apiJson<T[]>(restoreUrl(`/runs/${encodeURIComponent(request.runId)}/items`));
}

export function cancelRestoreRun(request: { runId: string }): Promise<ApiJsonResult<void>> {
  return apiJson(restoreUrl(`/runs/${encodeURIComponent(request.runId)}/cancel`), { method: 'POST' });
}

export function downloadRestoreReport(request: { runId: string }): Promise<Response> {
  return apiFetch(restoreUrl(`/runs/${encodeURIComponent(request.runId)}/report`));
}
