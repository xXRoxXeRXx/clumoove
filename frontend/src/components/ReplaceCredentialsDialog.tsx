import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { replaceBackupCredentials, type BackupConnectionRole } from '../api/backups';
import { listConnectionProfiles, type ConnectionProfilePublic } from '../api/profiles';
import { useToast } from '../contexts/useToast';
import { usePassphraseRequest } from '../hooks/usePassphraseRequest';
import type { BackupJob } from '../types';
import { apiErrorMessage } from '../utils/apiClient';
import { useApiError } from '../utils/apiError';
import { Field } from './Field';
import { PassphraseForm } from './PassphraseForm';

interface ReplaceCredentialsDialogProps {
  job: Pick<BackupJob, 'id' | 'imported' | 'source_provider' | 'target_provider'>;
  onClose: () => void;
}

/** Gives a backup job the credentials of a saved connection to the same account. */
export function ReplaceCredentialsDialog({ job, onClose }: ReplaceCredentialsDialogProps) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const toast = useToast();
  const { error, busy, send, clear } = usePassphraseRequest();
  const [profiles, setProfiles] = useState<ConnectionProfilePublic[] | null>(null);
  const [profilesError, setProfilesError] = useState('');
  // An imported backup has no source.
  const [role, setRole] = useState<BackupConnectionRole>(job.imported ? 'target' : 'source');
  const [profileId, setProfileId] = useState('');
  // The server can only compare the name of the account, so the user has to vouch for it.
  const [needsConfirmation, setNeedsConfirmation] = useState(false);
  const [accountConfirmed, setAccountConfirmed] = useState(false);

  useEffect(() => {
    const controller = new AbortController();
    void listConnectionProfiles(controller.signal).then((result) => {
      if (controller.signal.aborted) return;
      if (result.ok === false) setProfilesError(apiErrorMessage(result, translateApiError, t('backup.actionFailed')));
      else setProfiles(result.data?.profiles ?? []);
    });
    return () => controller.abort();
  }, [t, translateApiError]);

  const provider = role === 'source' ? job.source_provider : job.target_provider;
  const matching = profiles?.filter((profile) => profile.provider === provider);

  const chooseProfile = (id: string) => {
    setProfileId(id);
    setNeedsConfirmation(false);
    setAccountConfirmed(false);
    clear();
  };

  const submit = async () => {
    const replaced = await send(
      () => replaceBackupCredentials({ backupId: job.id, role, profileId, accountConfirmed }),
      (failure) => {
        if (failure.errorCode === 'BACKUP_ACCOUNT_UNCONFIRMED') setNeedsConfirmation(true);
        return apiErrorMessage(failure, translateApiError, t('backup.actionFailed'));
      },
    );
    if (!replaced) return;
    toast(t(role === 'source' ? 'backup.credentialsSourceReplaced' : 'backup.credentialsTargetReplaced'), 'success');
    onClose();
  };

  return (
    <PassphraseForm
      title={t('backup.credentialsTitle')}
      submitLabel={t('backup.credentialsSubmit')}
      busy={busy}
      canSubmit={profileId !== '' && (!needsConfirmation || accountConfirmed)}
      error={error || profilesError}
      onSubmit={() => void submit()}
      onClose={onClose}
    >
      <p className="text-sm text-[var(--color-text-secondary)]">{t('backup.credentialsHint')}</p>
      {!job.imported && (
        <Field label={t('backup.credentialsRole')}>
          <select className="ui-input w-full px-3 py-2" value={role} disabled={busy} onChange={(event) => { setRole(event.target.value as BackupConnectionRole); chooseProfile(''); }}>
            <option value="source">{t('migrations.source')} ({job.source_provider})</option>
            <option value="target">{t('migrations.target')} ({job.target_provider})</option>
          </select>
        </Field>
      )}
      <Field label={t('backup.credentialsConnection')} hint={matching?.length === 0 ? t('backup.credentialsNoConnections', { provider }) : t('backup.credentialsConnectionHint')}>
        <select className="ui-input w-full px-3 py-2" value={profileId} disabled={busy || !matching?.length} onChange={(event) => chooseProfile(event.target.value)}>
          <option value="">{t('backup.restoreChooseTarget')}</option>
          {matching?.map((profile) => {
            const account = profile.oauth_user || profile.username;
            return <option key={profile.id} value={profile.id}>{profile.name}{account ? ` (${account})` : ''}</option>;
          })}
        </select>
      </Field>
      {needsConfirmation && (
        <label className="flex items-start gap-2 text-sm text-[var(--color-text-primary)]">
          <input
            type="checkbox"
            className="mt-0.5 shrink-0"
            checked={accountConfirmed}
            disabled={busy}
            onChange={(event) => setAccountConfirmed(event.target.checked)}
          />
          <span>{t('backup.credentialsConfirmAccount')}</span>
        </label>
      )}
    </PassphraseForm>
  );
}
