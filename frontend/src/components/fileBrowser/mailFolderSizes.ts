import { useEffect, useState } from 'react';
import { fetchMailFolderSizes, type MailFolderSize } from '../../api/migrations';
import type { MigrationConfig } from '../../types';

const isSpamOrTrash = (role?: string) => role === 'junk' || role === 'trash';

/**
 * Estimates the size of the selected mail folders. With includeSubfolders, a folder
 * stands for everything below it except spam and trash.
 */
export function mailSelectionBytes(folders: MailFolderSize[], selectedPaths: string[], includeSubfolders: boolean): number {
  const selected = new Set(selectedPaths);
  const covers = (folder: MailFolderSize) => {
    if (selected.has(folder.path)) return true;
    if (!includeSubfolders || isSpamOrTrash(folder.role)) return false;
    return selectedPaths.some((path) => folder.path.startsWith(path === '/' ? path : `${path}/`));
  };
  let allMail = 0;
  let others = 0;
  for (const folder of folders) {
    if (!covers(folder)) continue;
    if (folder.role === 'all') allMail += folder.size_bytes;
    else others += folder.size_bytes;
  }
  // "All Mail" of Gmail shows the messages of the other folders again.
  return Math.max(allMail, others);
}

/** Loads the size of every source folder once, or returns null while it is unknown. */
export function useMailFolderSizes(credentials: MigrationConfig, enabled: boolean): MailFolderSize[] | null {
  const [folders, setFolders] = useState<MailFolderSize[] | null>(null);
  const { source_url, source_username, source_password, source_provider, source_profile_id } = credentials;

  useEffect(() => {
    if (!enabled) return;
    const controller = new AbortController();
    void fetchMailFolderSizes({
      signal: controller.signal,
      payload: { source_url, source_username, source_password, source_provider, source_profile_id },
    }).then((result) => {
      // The estimate is optional: without sizes the notice only names the limit.
      if (!controller.signal.aborted && result.ok && result.data?.success) setFolders(result.data.folders ?? null);
    }).catch(() => undefined);
    return () => {
      controller.abort();
      setFolders(null);
    };
  }, [enabled, source_url, source_username, source_password, source_provider, source_profile_id]);

  return folders;
}
