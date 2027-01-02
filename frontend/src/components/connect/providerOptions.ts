import type { ProviderId } from '../../types';

export type ProviderChoiceId = ProviderId | 'microsoft365';

export type ProviderCategory = 'storage' | 'mail';

export interface ProviderOption {
  id: ProviderChoiceId;
  name: string;
  category: ProviderCategory;
}

export interface BuildProviderOptionsInput {
  localStorageEnabled?: boolean;
  oauthProviders?: Record<string, boolean>;
}

export function toBackendProvider(choice: ProviderChoiceId): ProviderId {
  return choice === 'microsoft365' ? 'onedrive' : choice;
}

export function buildProviderOptions({
  localStorageEnabled = false,
  oauthProviders = {},
}: BuildProviderOptionsInput = {}): ProviderOption[] {
  return [
    { id: 'nextcloud', name: 'Nextcloud', category: 'storage' },
    { id: 'opencloud', name: 'OpenCloud', category: 'storage' },
    { id: 'seafile', name: 'Seafile', category: 'storage' },
    { id: 'webdav', name: 'WebDAV', category: 'storage' },
    { id: 'magentacloud', name: 'MagentaCLOUD', category: 'storage' },
    { id: 'koofr', name: 'Koofr', category: 'storage' },
    { id: 'smb', name: 'SMB/CIFS', category: 'storage' },
    { id: 's3', name: 'S3', category: 'storage' },
    { id: 'sftp', name: 'SFTP', category: 'storage' },
    { id: 'ftp', name: 'FTPS', category: 'storage' },
    { id: 'mega', name: 'MEGA', category: 'storage' },
    ...(localStorageEnabled ? [{ id: 'immich' as const, name: 'Immich', category: 'storage' as const }] : []),
    ...(oauthProviders.dropbox ? [{ id: 'dropbox' as const, name: 'Dropbox', category: 'storage' as const }] : []),
    ...(oauthProviders.google ? [{ id: 'google' as const, name: 'Google', category: 'storage' as const }] : []),
    ...(oauthProviders.onedrive
      ? [
          { id: 'onedrive' as const, name: 'OneDrive Personal', category: 'storage' as const },
          { id: 'microsoft365' as const, name: 'Microsoft 365', category: 'storage' as const },
        ]
      : []),
    ...(oauthProviders.sharepoint ? [{ id: 'sharepoint' as const, name: 'SharePoint', category: 'storage' as const }] : []),
    ...(oauthProviders.hidrive ? [{ id: 'hidrive' as const, name: 'HiDrive', category: 'storage' as const }] : []),
    ...(oauthProviders.box ? [{ id: 'box' as const, name: 'Box', category: 'storage' as const }] : []),
    ...(localStorageEnabled ? [{ id: 'local' as const, name: 'Local', category: 'storage' as const }] : []),
    { id: 'imap', name: 'IMAP', category: 'mail' },
    { id: 'gmail', name: 'Gmail', category: 'mail' },
    ...(oauthProviders.outlook ? [{ id: 'outlook' as const, name: 'Outlook / Microsoft 365', category: 'mail' as const }] : []),
  ];
}
