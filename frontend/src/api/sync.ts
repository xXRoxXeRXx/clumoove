import type { CloudFile } from '../types';
import { apiFetch, apiJson, type ApiJsonResult } from '../utils/apiClient';

export type SyncRequest = { syncId: string };
export type SyncDirectoryResponse = {
  success?: boolean;
  items?: CloudFile[];
  files?: CloudFile[];
  error_code?: string;
};
export type SyncMutationResponse = {
  success?: boolean;
  error_code?: string;
};
export type CreateSyncResponse = {
  id?: string;
  success?: boolean;
  error_code?: string;
};

const jsonHeaders = { 'Content-Type': 'application/json' };
const url = ({ syncId }: SyncRequest, suffix = '') => `/api/sync/${encodeURIComponent(syncId)}${suffix}`;

export function getSync<T>(request: SyncRequest & { signal?: AbortSignal }): Promise<ApiJsonResult<T>> {
  return apiJson<T>(url(request), request.signal ? { signal: request.signal } : undefined);
}

export function startSync(request: SyncRequest & { signal?: AbortSignal }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/start'), { method: 'POST', signal: request.signal });
}

export function pauseSync(request: SyncRequest): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/pause'), { method: 'POST' });
}

export function resumeSync(request: SyncRequest): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/resume'), { method: 'POST' });
}

export function deleteSync(request: SyncRequest): Promise<ApiJsonResult<void>> {
  return apiJson(url(request), { method: 'DELETE' });
}

export function updateSyncBandwidth(request: SyncRequest & { limitMbps: number }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/bandwidth'), {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify({ limit_mbps: request.limitMbps }),
  });
}

export function createSync(request: { payload: Record<string, unknown>; signal?: AbortSignal }): Promise<ApiJsonResult<CreateSyncResponse>> {
  return apiJson<CreateSyncResponse>('/api/sync', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify(request.payload),
    signal: request.signal,
  });
}

export function updateSyncThreads(request: SyncRequest & { threads: number }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/threads'), {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify({ threads: request.threads }),
  });
}

export function reauthenticateSync(request: SyncRequest & {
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

export function downloadSyncReport(request: SyncRequest): Promise<Response> {
  return apiFetch(url(request, '/report'));
}

export function syncStreamUrl(): string {
  return '/api/sync/stream';
}

export function syncErrorsUrl(request: SyncRequest): string {
  return url(request, '/errors');
}

export function browseSyncDirectory(request: SyncRequest & { role: 'source' | 'target'; path: string; signal?: AbortSignal }): Promise<ApiJsonResult<SyncDirectoryResponse>> {
  const params = new URLSearchParams({ role: request.role, path: request.path });
  return apiJson<SyncDirectoryResponse>(`${url(request, '/browse')}?${params}`, request.signal ? { signal: request.signal } : undefined);
}

export function createSyncDirectory(request: SyncRequest & { role: 'target'; path: string; name: string; signal?: AbortSignal }): Promise<ApiJsonResult<SyncMutationResponse>> {
  return apiJson<SyncMutationResponse>(url(request, '/mkdir'), {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify({ role: request.role, path: request.path, name: request.name }),
    signal: request.signal,
  });
}

export function updateSyncScope(request: SyncRequest & { scope: Record<string, unknown> }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/scope'), {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify(request.scope),
  });
}

export function updateSyncSchedule(request: SyncRequest & { intervalMinutes: number }): Promise<ApiJsonResult<void>> {
  return apiJson(url(request, '/schedule'), {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify({ interval_minutes: request.intervalMinutes }),
  });
}
