import React, { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';
import { Dialog, DialogHeader } from '@astryxdesign/core/Dialog';
import type { BackupJob } from '../types';
import { useApiError } from '../utils/apiError';
import { apiErrorMessage } from '../utils/apiClient';
import { updateBackup } from '../api/backups';
import { useToast } from '../contexts/useToast';
import { BackupOptionsForm } from './BackupOptionsForm';
import { Button } from './Button';

interface EditBackupModalProps {
  job: BackupJob;
  onClose: () => void;
  onSuccess: (updatedJob: BackupJob) => void;
}

export const EditBackupModal: React.FC<EditBackupModalProps> = ({
  job,
  onClose,
  onSuccess,
}) => {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const toast = useToast();

  const [cronExpression, setCronExpression] = useState(job.cron_expression || '0 2 * * *');
  const [timezone, setTimezone] = useState(job.timezone || 'UTC');
  const [retentionCount, setRetentionCount] = useState(job.retention_count || 30);
  const [threads, setThreads] = useState(job.threads || 8);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const handleSave = async (e: React.FormEvent) => {
    e.preventDefault();
    setSaving(true);
    setError(null);

    try {
      const result = await updateBackup<BackupJob>({
        backupId: job.id,
        payload: {
          cron_expression: cronExpression,
          timezone,
          retention_count: retentionCount,
          threads,
        },
      });

      if (result.ok === false) {
        throw new Error(apiErrorMessage(result, translateApiError, t('backup.actionFailed')));
      }

      toast(t('backup.editSuccess'), 'success');
      onSuccess(result.data);
      onClose();
    } catch (err: unknown) {
      const msg = err instanceof Error ? err.message : t('backup.actionFailed');
      setError(msg);
      toast(msg, 'error');
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog
      isOpen
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
      purpose="form"
      width={672}
      maxHeight="90dvh"
      padding={0}
    >
      <div className="flex flex-col max-h-[90dvh] overflow-hidden">
        <DialogHeader
          title={t('backup.editTitle')}
          onOpenChange={(open) => {
            if (!open) onClose();
          }}
          hasDivider
          className="shrink-0 p-4"
        />

        <form onSubmit={handleSave} className="flex flex-col flex-1 overflow-hidden">
          <div className="flex-1 overflow-y-auto p-4 space-y-4">
            {error && (
              <div role="alert">
                <Banner status="error" title={error} />
              </div>
            )}

            <BackupOptionsForm
              cronExpression={cronExpression}
              setCronExpression={setCronExpression}
              timezone={timezone}
              setTimezone={setTimezone}
              retentionCount={retentionCount}
              setRetentionCount={setRetentionCount}
              threads={threads}
              setThreads={setThreads}
              error={error}
              encryption={job.encrypted === null ? undefined : (
                <div role="note">
                  <Banner
                    status="info"
                    title={t(job.encrypted ? 'backup.encrypted' : 'backup.notEncrypted')}
                    description={t(job.encrypted ? 'backup.encryptionFixed' : 'backup.moveToEncryption')}
                  />
                </div>
              )}
            />
          </div>

          <div className="flex items-center justify-end gap-3 p-4 border-t border-[var(--color-border)] bg-[var(--color-background-surface)]">
            <Button
              type="button"
              variant="secondary"
              size="sm"
              onClick={onClose}
              disabled={saving}
            >
              {t('common.close')}
            </Button>
            <Button
              type="submit"
              variant="primary"
              size="sm"
              loading={saving}
            >
              {saving ? t('common.saving') : t('backup.editSave')}
            </Button>
          </div>
        </form>
      </div>
    </Dialog>
  );
};
