import type { ProviderId } from '../../types';

export type ProviderChoiceId = ProviderId | 'microsoft365';

export interface ProviderOption {
  id: ProviderChoiceId;
  name: string;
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
    { id: 'nextcloud', name: 'Nextcloud' },
    { id: 'opencloud', name: 'OpenCloud' },
    { id: 'seafile', name: 'Seafile' },
    { id: 'webdav', name: 'WebDAV' },
    { id: 'magentacloud', name: 'MagentaCLOUD' },
    { id: 'koofr', name: 'Koofr' },
    { id: 'smb', name: 'SMB/CIFS' },
    { id: 's3', name: 'S3' },
    { id: 'sftp', name: 'SFTP' },
    { id: 'ftp', name: 'FTPS' },
    { id: 'mega', name: 'MEGA' },
    ...(localStorageEnabled ? [{ id: 'immich' as const, name: 'Immich' }] : []),
    ...(oauthProviders.dropbox ? [{ id: 'dropbox' as const, name: 'Dropbox' }] : []),
    ...(oauthProviders.google ? [{ id: 'google' as const, name: 'Google' }] : []),
    ...(oauthProviders.onedrive
      ? [
          { id: 'onedrive' as const, name: 'OneDrive Personal' },
          { id: 'microsoft365' as const, name: 'Microsoft 365' },
        ]
      : []),
    ...(oauthProviders.sharepoint ? [{ id: 'sharepoint' as const, name: 'SharePoint' }] : []),
    ...(oauthProviders.hidrive ? [{ id: 'hidrive' as const, name: 'HiDrive' }] : []),
    ...(oauthProviders.box ? [{ id: 'box' as const, name: 'Box' }] : []),
    ...(localStorageEnabled ? [{ id: 'local' as const, name: 'Local' }] : []),
  ];
}
