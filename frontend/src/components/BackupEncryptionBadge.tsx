import { useTranslation } from 'react-i18next';
import { Badge } from './Badge';

/** Says whether a passphrase protects the stored contents of a backup, unless the server does not know its format. */
export function BackupEncryptionBadge({ encrypted }: { encrypted: boolean | null }) {
  const { t } = useTranslation();
  if (encrypted === null) return null;
  return <Badge variant={encrypted ? 'success' : 'muted'} label={t(encrypted ? 'backup.encrypted' : 'backup.notEncrypted')} size="sm" />;
}
