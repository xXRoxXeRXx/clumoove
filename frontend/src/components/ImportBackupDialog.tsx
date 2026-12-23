import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';
import { findBackupRepositories, importBackup, type FoundRepository } from '../api/backups';
import { listConnectionProfiles, type ConnectionProfilePublic } from '../api/profiles';
import { useToast } from '../contexts/useToast';
import { usePassphraseRequest } from '../hooks/usePassphraseRequest';
import { apiErrorMessage } from '../utils/apiClient';
import { useApiError } from '../utils/apiError';
import { useFormat } from '../utils/format';
import { Field } from './Field';
import { PassphraseField } from './PassphraseField';
import { PassphraseForm } from './PassphraseForm';

interface ImportBackupDialogProps {
  onImported: (backupId: string) => void;
  onClose: () => void;
}

/** Makes an encrypted backup of another or a lost Clumoove instance available for restoring. */
export function ImportBackupDialog({ onImported, onClose }: ImportBackupDialogProps) {
  const { t } = useTranslation();
  const { formatDateTime } = useFormat();
  const translateApiError = useApiError();
  const toast = useToast();
  const { passphrase, error, busy, send, clear, field } = usePassphraseRequest();
  const [profiles, setProfiles] = useState<ConnectionProfilePublic[] | null>(null);
  const [profilesError, setProfilesError] = useState('');
  const [profileId, setProfileId] = useState('');
  const [targetDir, setTargetDir] = useState('/');
  const [found, setFound] = useState<FoundRepository[] | null>(null);
  const [repositoryId, setRepositoryId] = useState('');

  useEffect(() => {
    const controller = new AbortController();
    void listConnectionProfiles(controller.signal).then((result) => {
      if (controller.signal.aborted) return;
      if (result.ok === false) setProfilesError(apiErrorMessage(result, translateApiError, t('backup.actionFailed')));
      else setProfiles((result.data?.profiles ?? []).filter((profile) => profile.provider !== 'immich'));
    });
    return () => controller.abort();
  }, [t, translateApiError]);

  const location = { targetProfileId: profileId, targetDir };
  const importable = found?.filter((repository) => repository.importable) ?? [];

  // What was found belongs to the location that was searched.
  const changeLocation = (change: () => void) => {
    change();
    setFound(null);
    setRepositoryId('');
    clear();
  };

  const search = async () => {
    const result = await send(
      () => findBackupRepositories(location),
      (failure) => apiErrorMessage(failure, translateApiError, t('backup.actionFailed')),
    );
    if (!result) return;
    const repositories = result.data ?? [];
    setFound(repositories);
    setRepositoryId(repositories.find((repository) => repository.importable)?.repository_id ?? '');
  };

  const startImport = async () => {
    const result = await send(
      () => importBackup({ ...location, repositoryId, passphrase }),
      (failure) => apiErrorMessage(failure, translateApiError, t('backup.actionFailed')),
    );
    if (!result?.data) return;
    toast(t('backup.importStarted'), 'success');
    onImported(result.data.id);
  };

  const canImport = repositoryId !== '';
  return (
    <PassphraseForm
      title={t('backup.importTitle')}
      submitLabel={t(canImport ? 'backup.importSubmit' : 'backup.importSearch')}
      busy={busy}
      canSubmit={canImport ? passphrase !== '' : profileId !== '' && targetDir.trim() !== ''}
      error={error || profilesError}
      onSubmit={() => void (canImport ? startImport() : search())}
      onClose={onClose}
    >
      <p className="text-sm text-[var(--color-text-secondary)]">{t('backup.importHint')}</p>
      <Field label={t('backup.importConnection')} hint={profiles?.length === 0 ? t('backup.importNoConnections') : undefined}>
        <select className="ui-input w-full px-3 py-2" value={profileId} disabled={busy || !profiles?.length} onChange={(event) => changeLocation(() => setProfileId(event.target.value))}>
          <option value="">{t('backup.restoreChooseTarget')}</option>
          {profiles?.map((profile) => <option key={profile.id} value={profile.id}>{profile.name} ({profile.provider})</option>)}
        </select>
      </Field>
      <Field label={t('backup.importFolder')} hint={t('backup.importFolderHint')}>
        <input className="ui-input w-full px-3 py-2" value={targetDir} disabled={busy} autoComplete="off" spellCheck={false} onChange={(event) => changeLocation(() => setTargetDir(event.target.value))} />
      </Field>
      {found && importable.length === 0 && (
        <div role="alert">
          <Banner status="warning" title={t(found.length === 0 ? 'backup.importNothingFound' : 'backup.importNoCopy')} />
        </div>
      )}
      {importable.length > 0 && (
        <>
          <Field label={t('backup.importRepository')}>
            <select className="ui-input w-full px-3 py-2" value={repositoryId} disabled={busy} onChange={(event) => setRepositoryId(event.target.value)}>
              {importable.map((repository) => (
                <option key={repository.repository_id} value={repository.repository_id}>
                  {repository.copied_at ? `${formatDateTime(repository.copied_at)} · ` : ''}{repository.repository_id}
                </option>
              ))}
            </select>
          </Field>
          <PassphraseField label={t('backup.passphrase')} hint={t('backup.importPassphraseHint')} {...field} />
        </>
      )}
    </PassphraseForm>
  );
}
