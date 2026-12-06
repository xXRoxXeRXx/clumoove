import {
  batchDeleteFileEntries,
  batchMutateFileEntries,
  cancelCrossProfileFileTransfer,
  copyFileEntry,
  createArchiveTicket,
  createDirectory,
  createDownloadTicket,
  deleteFileEntry,
  listCrossProfileFileTransfers,
  listFileEntries,
  moveFileEntry,
  renameFileEntry,
  startCrossProfileFileTransfer,
  type FileMutationConflictStrategy,
} from '../../../api/files';

/** Which profile file requests act on. */
export type FileRequestContext = {
  profileId: string;
};

export type CrossProfileTransferRequest = {
  refs: string[];
  targetProfileId: string;
  targetParentRef: string | null;
  operation: 'copy' | 'move';
  strategy?: FileMutationConflictStrategy;
  signal?: AbortSignal;
};

/** File API operations bound to one active profile. */
export function createFileRequests({ profileId }: FileRequestContext) {
  return {
    createFolder: (name: string, parentRef: string | null, signal?: AbortSignal) =>
      createDirectory(profileId, name, parentRef, signal),
    downloadTicket: (ref: string, signal?: AbortSignal) =>
      createDownloadTicket(profileId, ref, signal),
    archiveTicket: (refs: string[]) => createArchiveTicket(profileId, refs),
    deleteEntry: (ref: string, recursive: boolean, signal?: AbortSignal) =>
      deleteFileEntry(profileId, ref, recursive, signal),
    batchDelete: (items: Array<{ ref: string; recursive: boolean }>) =>
      batchDeleteFileEntries(profileId, items),
    renameEntry: (ref: string, newName: string, strategy?: FileMutationConflictStrategy, signal?: AbortSignal) =>
      renameFileEntry(profileId, ref, newName, strategy, signal),
    copyEntry: (ref: string, destinationRef: string | null, strategy?: FileMutationConflictStrategy, signal?: AbortSignal) =>
      copyFileEntry(profileId, ref, destinationRef, strategy, signal),
    moveEntry: (ref: string, destinationRef: string | null, strategy?: FileMutationConflictStrategy, signal?: AbortSignal) =>
      moveFileEntry(profileId, ref, destinationRef, strategy, signal),
    batchMutate: (
      operation: 'copy' | 'move',
      refs: string[],
      destinationRef: string | null,
      strategy?: FileMutationConflictStrategy,
      signal?: AbortSignal,
    ) => batchMutateFileEntries(operation, profileId, refs, destinationRef, strategy, signal),
    /** Lists any profile, not only the bound one: the destination picker browses other profiles. */
    listDirectories: (targetProfileId: string, parentRef: string | null, signal?: AbortSignal) =>
      listFileEntries(targetProfileId, parentRef, undefined, signal),
    listTransfers: (signal?: AbortSignal) => listCrossProfileFileTransfers(profileId, signal),
    cancelTransfer: (transferId: string) => cancelCrossProfileFileTransfer(transferId),
    startCrossProfileTransfer: ({ refs, targetProfileId, targetParentRef, operation, strategy, signal }: CrossProfileTransferRequest) => {
      const signalArgs: [AbortSignal?] = signal ? [signal] : [];
      return startCrossProfileFileTransfer(
        profileId, refs, targetProfileId, targetParentRef, operation, strategy, ...signalArgs,
      );
    },
  };
}

export type FileRequests = ReturnType<typeof createFileRequests>;
