import { useTranslation } from 'react-i18next';
import { Badge } from './Badge';

/** Says whether a passphrase protects the stored contents of a backup. */
export function BackupEncryptionBadge({ encrypted }: { encrypted: boolean }) {
  const { t } = useTranslation();
  return <Badge variant={encrypted ? 'success' : 'muted'} label={t(encrypted ? 'backup.encrypted' : 'backup.notEncrypted')} size="sm" />;
}
