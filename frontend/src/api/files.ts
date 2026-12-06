import {
  apiFetch,
  apiJson,
  getConfiguredAccessToken,
  resolveApiUrl,
  type ApiJsonFailure,
  type ApiJsonResult,
} from '../utils/apiClient';

export type FileEntry = {
  ref: string;
  parent_ref?: string;
  name: string;
  display_path: string;
  kind: 'file' | 'directory';
  size: number;
  modified_at?: string | null;
  mime_type?: string;
  allowed_actions: string[];
};

export type FileCapabilities = {
  browse: boolean;
  native_pagination: boolean;
  download: boolean;
  archive?: boolean;
  upload: boolean;
  mkdir: boolean;
  rename: boolean;
  move: boolean;
  copy?: boolean;
  delete_file: boolean;
  delete_empty_directory: boolean;
  delete_recursive_directory: boolean;
  conflict_skip: boolean;
  conflict_overwrite: boolean;
  conflict_overwrite_atomic: boolean;
  conflict_rename: boolean;
  native_copy: boolean;
  range_download: boolean;
  thumbnails: boolean;
};

export type FileEntriesResponse = {
  entries: FileEntry[];
  next_cursor?: string | null;
};

export type FileBreadcrumb = {
  ref: string;
  name: string;
};

type FileCapabilitiesResponse = {
  capabilities: FileCapabilities;
};

export type DownloadTicketResponse = {
  download_url: string;
};

export type ResolveFilePathResponse = {
  ref: string;
  breadcrumbs: FileBreadcrumb[];
  fallback: boolean;
};

export type UploadConflictStrategy = 'SKIP' | 'OVERWRITE' | 'RENAME';

export type FileMutationConflictStrategy = 'SKIP' | 'OVERWRITE' | 'RENAME';

export type FileMutationResponse = {
  success: boolean;
  status: string;
  name: string;
  native: boolean;
};

export type BatchItemResult = {
  ref: string;
  status: 'deleted' | 'copied' | 'moved' | 'conflict' | 'failed' | 'not_attempted';
  error_code?: string;
};

export type BatchMutationResponse = {
  results: BatchItemResult[];
  conflict_strategies?: FileMutationConflictStrategy[];
};

export type FileTransferResponse = { transfer_id: string };
export type FileTransferSummary = {
  id: string; operation: 'copy' | 'move'; status: string; source_profile_name: string; target_profile_name: string;
  total_files: number; processed_files: number; failed_files: number; skipped_files: number;
};

export async function startCrossProfileFileTransfer(
  sourceProfileId: string, refs: string[], targetProfileId: string,
  targetParentRef: string | null, operation: 'copy' | 'move', conflictStrategy?: FileMutationConflictStrategy, signal?: AbortSignal,
): Promise<ApiJsonResult<FileTransferResponse>> {
  const init = requestInit(signal);
  init.body = JSON.stringify({
    refs,
    target_profile_id: targetProfileId,
    ...(targetParentRef ? { target_parent_ref: targetParentRef } : {}),
    operation,
    ...(conflictStrategy ? { conflict_strategy: conflictStrategy } : {}),
  });
  return apiJson<FileTransferResponse>(profileUrl(sourceProfileId, '/transfers'), init);
}

export async function listCrossProfileFileTransfers(
  profileId: string,
  signal?: AbortSignal,
): Promise<ApiJsonResult<{ transfers: FileTransferSummary[] }>> {
  return apiJson<{ transfers: FileTransferSummary[] }>(profileUrl(profileId, '/transfers'), signal ? { signal } : undefined);
}

export async function cancelCrossProfileFileTransfer(
  transferId: string,
  signal?: AbortSignal,
): Promise<ApiJsonResult<Record<string, never>>> {
  return apiJson<Record<string, never>>(`/api/files/transfers/${encodeURIComponent(transferId)}/cancel`, requestInit(signal));
}

export type FileMutationFailure = ApiJsonFailure<FileMutationResponse> & {
  data?: { conflict_strategies?: FileMutationConflictStrategy[] };
};

export type FileMutationResult = ApiJsonResult<FileMutationResponse>;

export type UploadFileResponse = {
  status: 'uploaded' | 'skipped' | 'renamed';
  name: string;
};

export type UploadProgress = {
  loaded: number;
  total: number;
};

function profileUrl(profileId: string, suffix: string): string {
  return `/api/files/profiles/${encodeURIComponent(profileId)}${suffix}`;
}

function requestInit(signal?: AbortSignal): RequestInit {
  return {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    ...(signal ? { signal } : {}),
  };
}

export async function getFileCapabilities(
  profileId: string,
  signal?: AbortSignal,
): Promise<ApiJsonResult<FileCapabilitiesResponse>> {
  return apiJson<FileCapabilitiesResponse>(profileUrl(profileId, '/capabilities'), signal ? { signal } : undefined);
}

export async function listFileEntries(
  profileId: string,
  parentRef: string | null,
  cursor?: string,
  signal?: AbortSignal,
): Promise<ApiJsonResult<FileEntriesResponse>> {
  const body: { resource_type: 'files'; parent_ref?: string; cursor?: string } = { resource_type: 'files' };
  if (parentRef) body.parent_ref = parentRef;
  if (cursor) body.cursor = cursor;
  const init = requestInit(signal);
  init.body = JSON.stringify(body);
  return apiJson<FileEntriesResponse>(profileUrl(profileId, '/entries:list'), init);
}

export async function createDownloadTicket(
  profileId: string,
  ref: string,
  signal?: AbortSignal,
): Promise<ApiJsonResult<DownloadTicketResponse>> {
  const init = requestInit(signal);
  init.body = JSON.stringify({ ref });
  return apiJson<DownloadTicketResponse>(profileUrl(profileId, '/download-tickets'), init);
}

export async function resolveFilePath(
  profileId: string,
  path: string,
  signal?: AbortSignal,
): Promise<ApiJsonResult<ResolveFilePathResponse>> {
  const init = requestInit(signal);
  init.body = JSON.stringify({ resource_type: 'files', path });
  return apiJson<ResolveFilePathResponse>(profileUrl(profileId, '/entries:resolve'), init);
}

export type CreateDirectoryResponse = {
  success: boolean;
  name: string;
};

export async function createDirectory(
  profileId: string,
  name: string,
  parentRef: string | null,
  signal?: AbortSignal,
): Promise<ApiJsonResult<CreateDirectoryResponse>> {
  const body: { name: string; parent_ref?: string } = { name };
  if (parentRef) body.parent_ref = parentRef;
  const init = requestInit(signal);
  init.body = JSON.stringify(body);
  return apiJson<CreateDirectoryResponse>(profileUrl(profileId, '/directories'), init);
}

export async function createArchiveTicket(
  profileId: string,
  refs: string[],
  signal?: AbortSignal,
): Promise<ApiJsonResult<DownloadTicketResponse>> {
  const init = requestInit(signal);
  init.body = JSON.stringify({ refs });
  return apiJson<DownloadTicketResponse>(profileUrl(profileId, '/archive-tickets'), init);
}

export async function deleteFileEntry(
  profileId: string,
  ref: string,
  recursive: boolean,
  signal?: AbortSignal,
): Promise<ApiJsonResult<Record<string, never>>> {
  const init = requestInit(signal);
  init.method = 'DELETE';
  init.body = JSON.stringify({ ref, recursive });
  return apiJson<Record<string, never>>(profileUrl(profileId, '/entries'), init);
}

export async function batchDeleteFileEntries(
  profileId: string,
  items: Array<{ ref: string; recursive: boolean }>,
  signal?: AbortSignal,
): Promise<ApiJsonResult<BatchMutationResponse>> {
  const init = requestInit(signal);
  init.body = JSON.stringify({ items });
  return apiJson<BatchMutationResponse>(profileUrl(profileId, '/entries:batch-delete'), init);
}

type FileMutationRequest = {
  ref: string;
  destination_parent_ref?: string;
  new_name?: string;
  conflict_strategy?: FileMutationConflictStrategy;
};

async function mutateFileEntry(
  operation: 'rename' | 'copy' | 'move',
  profileId: string,
  body: FileMutationRequest,
  signal?: AbortSignal,
): Promise<FileMutationResult> {
  const init = requestInit(signal);
  init.body = JSON.stringify(body);
  return apiJson<FileMutationResponse>(profileUrl(profileId, `/entries:${operation}`), init);
}

export function renameFileEntry(
  profileId: string,
  ref: string,
  newName: string,
  conflictStrategy?: FileMutationConflictStrategy,
  signal?: AbortSignal,
): Promise<FileMutationResult> {
  return mutateFileEntry('rename', profileId, {
    ref,
    new_name: newName,
    ...(conflictStrategy ? { conflict_strategy: conflictStrategy } : {}),
  }, signal);
}

export function copyFileEntry(
  profileId: string,
  ref: string,
  destinationParentRef: string | null,
  conflictStrategy?: FileMutationConflictStrategy,
  signal?: AbortSignal,
): Promise<FileMutationResult> {
  return mutateFileEntry('copy', profileId, {
    ref,
    ...(destinationParentRef ? { destination_parent_ref: destinationParentRef } : {}),
    ...(conflictStrategy ? { conflict_strategy: conflictStrategy } : {}),
  }, signal);
}

export function moveFileEntry(
  profileId: string,
  ref: string,
  destinationParentRef: string | null,
  conflictStrategy?: FileMutationConflictStrategy,
  signal?: AbortSignal,
): Promise<FileMutationResult> {
  return mutateFileEntry('move', profileId, {
    ref,
    ...(destinationParentRef ? { destination_parent_ref: destinationParentRef } : {}),
    ...(conflictStrategy ? { conflict_strategy: conflictStrategy } : {}),
  }, signal);
}

export async function batchMutateFileEntries(
  operation: 'copy' | 'move',
  profileId: string,
  refs: string[],
  destinationParentRef: string | null,
  conflictStrategy?: FileMutationConflictStrategy,
  signal?: AbortSignal,
): Promise<ApiJsonResult<BatchMutationResponse>> {
  const init = requestInit(signal);
  init.body = JSON.stringify({
    refs,
    ...(destinationParentRef ? { destination_parent_ref: destinationParentRef } : {}),
    ...(conflictStrategy ? { conflict_strategy: conflictStrategy } : {}),
  });
  return apiJson<BatchMutationResponse>(profileUrl(profileId, `/entries:batch-${operation}`), init);
}

function encodeHeaderFileName(name: string): string {
  const bytes = new TextEncoder().encode(name);
  let binary = '';
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '');
}

function uploadError(xhr: XMLHttpRequest): ApiJsonFailure<UploadFileResponse> {
  let errorCode = 'UNKNOWN';
  try {
    const body: unknown = JSON.parse(xhr.responseText);
    if (typeof body === 'object' && body !== null && 'error_code' in body && typeof body.error_code === 'string') {
      errorCode = body.error_code;
    }
  } catch {
    // Upload responses are deliberately exposed only as machine-readable codes.
  }
  return { ok: false, status: xhr.status, errorCode, networkError: xhr.status === 0 };
}

export function uploadFile(
  profileId: string,
  file: File,
  parentRef: string | null,
  strategy: UploadConflictStrategy,
  onProgress: (progress: UploadProgress) => void,
  signal?: AbortSignal,
): Promise<ApiJsonResult<UploadFileResponse>> {
  return new Promise((resolve) => {
    const xhr = new XMLHttpRequest();
    const cleanup = () => signal?.removeEventListener('abort', abort);
    const abort = () => xhr.abort();
    signal?.addEventListener('abort', abort, { once: true });
    xhr.open('PUT', resolveApiUrl(profileUrl(profileId, '/content')));
    const token = getConfiguredAccessToken();
    if (token) xhr.setRequestHeader('Authorization', `Bearer ${token}`);
    xhr.setRequestHeader('X-Clumoove-File-Name', encodeHeaderFileName(file.name));
    xhr.setRequestHeader('X-Clumoove-Conflict-Strategy', strategy);
    if (parentRef) xhr.setRequestHeader('X-Clumoove-Parent-Ref', parentRef);
    xhr.upload.onprogress = (event) => {
      if (event.lengthComputable) onProgress({ loaded: event.loaded, total: event.total });
    };
    xhr.onerror = () => {
      cleanup();
      resolve({ ok: false, status: 0, errorCode: 'UNKNOWN', networkError: true });
    };
    xhr.onabort = () => {
      cleanup();
      resolve({ ok: false, status: 0, errorCode: 'UNKNOWN', networkError: true });
    };
    xhr.onload = () => {
      cleanup();
      if (xhr.status < 200 || xhr.status >= 300) {
        resolve(uploadError(xhr));
        return;
      }
      try {
        const body = JSON.parse(xhr.responseText) as UploadFileResponse;
        if ((body.status !== 'uploaded' && body.status !== 'skipped' && body.status !== 'renamed') || typeof body.name !== 'string') {
          resolve({ ok: false, status: xhr.status, errorCode: 'UNKNOWN', networkError: false });
          return;
        }
        resolve({ ok: true, status: xhr.status, data: body });
      } catch {
        resolve({ ok: false, status: xhr.status, errorCode: 'UNKNOWN', networkError: false });
      }
    };
    xhr.send(file);
  });
}

export type ThumbnailFetchResult = {
  blob: Blob | null;
  status: number;
};

export async function getFileThumbnailResult(
  profileId: string,
  ref: string,
  width?: number,
  height?: number,
  signal?: AbortSignal,
): Promise<ThumbnailFetchResult> {
  const body: { ref: string; width?: number; height?: number } = { ref };
  if (width) body.width = width;
  if (height) body.height = height;

  try {
    const response = await apiFetch(profileUrl(profileId, '/thumbnail'), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
      signal,
    });
    if (!response.ok) {
      return { blob: null, status: response.status };
    }
    const blob = await response.blob();
    return { blob, status: response.status };
  } catch {
    return { blob: null, status: 0 };
  }
}

export async function getFileThumbnail(
  profileId: string,
  ref: string,
  width?: number,
  height?: number,
  signal?: AbortSignal,
): Promise<Blob | null> {
  const result = await getFileThumbnailResult(profileId, ref, width, height, signal);
  return result.blob;
}
