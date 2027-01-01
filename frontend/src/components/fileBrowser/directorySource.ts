import { isMailProvider, type CloudFile, type MigrationConfig } from '../../types';
import {
  browseMigrationSource,
  browseMigrationTarget,
  createMigrationTargetDirectory,
} from '../../api/migrations';
import { browseSyncDirectory, createSyncDirectory } from '../../api/sync';
import type { ApiJsonResult } from '../../utils/apiClient';

export type DirectoryResponse = {
  success?: boolean;
  items?: CloudFile[];
  files?: CloudFile[];
  error_code?: string;
};

type MutationResponse = { success?: boolean; error_code?: string };

/** Where the source tree and the target folder picker get their folders from. */
export interface DirectorySource {
  browseSource: (path: string, signal: AbortSignal) => Promise<ApiJsonResult<DirectoryResponse>>;
  browseTarget: (path: string, signal: AbortSignal) => Promise<ApiJsonResult<DirectoryResponse>>;
  createTargetFolder: (parentPath: string, name: string, signal: AbortSignal) => Promise<ApiJsonResult<MutationResponse>>;
}

/** Folders have paths like "/a/b"; the root is "/". */
export function joinPath(parentPath: string, name: string): string {
  return parentPath === '/' ? `/${name}` : `${parentPath}/${name}`;
}

/** Folders first, then files, each sorted by name without regard to case. */
export function sortEntries(entries: CloudFile[]): CloudFile[] {
  return [...entries].sort((a, b) => {
    if (a.is_dir !== b.is_dir) return a.is_dir ? -1 : 1;
    return a.name.localeCompare(b.name, undefined, { sensitivity: 'base' });
  });
}

/** Browses the two connections of a job that does not exist yet. */
export function connectionDirectorySource(credentials: MigrationConfig): DirectorySource {
  const target = {
    target_url: credentials.target_url,
    target_username: credentials.target_username,
    target_password: credentials.target_password,
    target_provider: credentials.target_provider,
    target_profile_id: credentials.target_profile_id,
  };
  return {
    browseSource: (path, signal) => browseMigrationSource({
      signal,
      payload: {
        source_url: credentials.source_url,
        source_username: credentials.source_username,
        source_password: credentials.source_password,
        source_provider: credentials.source_provider,
        source_profile_id: credentials.source_profile_id,
        resource_type: isMailProvider(credentials.source_provider) ? 'mails' : 'files',
        path,
      },
    }),
    browseTarget: (path, signal) => browseMigrationTarget({ signal, payload: { ...target, path } }),
    createTargetFolder: (parentPath, name, signal) => createMigrationTargetDirectory({
      signal,
      payload: { ...target, path: joinPath(parentPath, name) },
    }),
  };
}

/** Browses an existing sync job with the credentials stored on the server. */
export function syncJobDirectorySource(syncId: string): DirectorySource {
  return {
    browseSource: (path, signal) => browseSyncDirectory({ syncId, role: 'source', path, signal }),
    browseTarget: (path, signal) => browseSyncDirectory({ syncId, role: 'target', path, signal }),
    createTargetFolder: (parentPath, name, signal) =>
      createSyncDirectory({ syncId, role: 'target', path: parentPath, name, signal }),
  };
}
