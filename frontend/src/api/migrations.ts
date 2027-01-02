import type { CloudFile } from '../types';
import { apiFetch, apiJson, type ApiJsonResult } from '../utils/apiClient';

export type MigrationRequest = { migrationId: string };
export type MigrationAction = 'pause' | 'resume' | 'cancel';
export type MigrationBrowseResponse = {
  success?: boolean;
  items?: CloudFile[];
  files?: CloudFile[];
  error_code?: string;
};
export type MigrationMutationResponse = {
  success?: boolean;
  error_code?: string;
};
export type StartMigrationResponse = {
  success?: boolean;
  migration_id?: string;
  error_code?: string;
};
export type ConnectMigrationResponse = {
  success?: boolean;
  files?: CloudFile[];
  error_code?: string;
};
export type MailFolder = {
  path: string;
  name: string;
  mailbox: string;
  delimiter?: string;
  special_use?: string;
  role?: string;
  no_select?: boolean;
  has_children?: boolean;
};
export type MailFoldersResponse = {
  success?: boolean;
  source_folders?: MailFolder[];
  target_folders?: MailFolder[];
  default_mapping?: Record<string, string>;
  default_selected?: string[];
  error_code?: string;
};

export type MailFolderSize = { path: string; role?: string; size_bytes: number };
export type MailFolderSizesResponse = {
  success?: boolean;
  folders?: MailFolderSize[];
  error_code?: string;
};

const jsonHeaders = { 'Content-Type': 'application/json' };
const url = ({ migrationId }: MigrationRequest, suffix = '') =>
  `/api/migration/${encodeURIComponent(migrationId)}${suffix}`;

export function getMigration<T>(request: MigrationRequest & { signal?: AbortSignal }): Promise<ApiJsonResult<T>> {
  return apiJson<T>(url(request), request.signal ? { signal: request.signal } : undefined);
}

export function controlMigration(request: MigrationRequest & { action: MigrationAction }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, `/${request.action}`), { method: 'POST' });
}

export function deleteMigration(request: MigrationRequest): Promise<ApiJsonResult<void>> {
  return apiJson(url(request), { method: 'DELETE' });
}

export function updateMigrationBandwidth(request: MigrationRequest & { limitMbps: number }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/bandwidth'), {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify({ limit_mbps: request.limitMbps }),
  });
}

export function updateMigrationThreads(request: MigrationRequest & { threads: number }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/threads'), {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify({ threads: request.threads }),
  });
}

export function retryFailedMigration(request: MigrationRequest): Promise<ApiJsonResult<{ success?: boolean; retried?: number }>> {
  return apiJson(url(request, '/retry-failed'), { method: 'POST' });
}

export function startMigrationCatchUp(request: MigrationRequest): Promise<ApiJsonResult<{ success?: boolean; migration_id?: string }>> {
  return apiJson(url(request, '/catch-up'), { method: 'POST' });
}

export function reauthenticateMigration(request: MigrationRequest & {
  role: 'source' | 'target';
  accessToken: string;
  refreshToken?: string;
  expiresIn?: number;
}): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/reauth'), {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify({
      role: request.role,
      access_token: request.accessToken,
      refresh_token: request.refreshToken,
      expires_in: request.expiresIn,
    }),
  });
}

export function downloadMigrationReport(request: MigrationRequest): Promise<Response> {
  return apiFetch(url(request, '/report'));
}

export function migrationStreamUrl(request: MigrationRequest): string {
  return url(request, '/stream');
}

export function migrationErrorsUrl(request: MigrationRequest): string {
  return url(request, '/errors');
}

type FeatureRequest = { payload: Record<string, unknown>; signal?: AbortSignal };

export function browseMigrationSource(request: FeatureRequest): Promise<ApiJsonResult<MigrationBrowseResponse>> {
  return apiJson<MigrationBrowseResponse>('/api/migration/browse', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
    signal: request.signal,
  });
}

export function fetchMailFolderMapping(request: FeatureRequest): Promise<ApiJsonResult<MailFoldersResponse>> {
  return apiJson<MailFoldersResponse>('/api/migration/mail-folders', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
    signal: request.signal,
  });
}

export function fetchMailFolderSizes(request: FeatureRequest): Promise<ApiJsonResult<MailFolderSizesResponse>> {
  return apiJson<MailFolderSizesResponse>('/api/migration/mail-folders/sizes', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
    signal: request.signal,
  });
}

export function browseMigrationTarget(request: FeatureRequest): Promise<ApiJsonResult<MigrationBrowseResponse>> {
  return apiJson<MigrationBrowseResponse>('/api/migration/target/browse', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
    signal: request.signal,
  });
}

export function createMigrationTargetDirectory(request: FeatureRequest): Promise<ApiJsonResult<MigrationMutationResponse>> {
  return apiJson<MigrationMutationResponse>('/api/migration/target/mkdir', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
    signal: request.signal,
  });
}

export function startMigration(request: FeatureRequest): Promise<ApiJsonResult<StartMigrationResponse>> {
  return apiJson<StartMigrationResponse>('/api/migration/start', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
    signal: request.signal,
  });
}

export function testMigrationConnection(request: FeatureRequest): Promise<ApiJsonResult<MigrationMutationResponse>> {
  return apiJson<MigrationMutationResponse>('/api/migration/connect/test', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
    signal: request.signal,
  });
}

export function connectMigration(request: FeatureRequest): Promise<ApiJsonResult<ConnectMigrationResponse>> {
  return apiJson<ConnectMigrationResponse>('/api/migration/connect', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
    signal: request.signal,
  });
}
