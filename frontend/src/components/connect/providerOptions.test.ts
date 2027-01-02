import { describe, expect, it } from 'vitest';
import { buildProviderOptions, toBackendProvider } from './providerOptions';

describe('buildProviderOptions', () => {
  it('returns the base non-OAuth, non-local providers by default', () => {
    const ids = buildProviderOptions().map((option) => option.id);
    expect(ids).toEqual([
      'nextcloud',
      'opencloud',
      'seafile',
      'webdav',
      'magentacloud',
      'koofr',
      'smb',
      's3',
      'sftp',
      'ftp',
      'mega',
      'imap',
      'gmail',
    ]);
  });

  it('includes Immich and Local when localStorageEnabled is true', () => {
    const ids = buildProviderOptions({ localStorageEnabled: true }).map((option) => option.id);
    expect(ids).toContain('immich');
    expect(ids).toContain('local');
  });

  it('includes enabled OAuth providers including Microsoft 365 for OneDrive', () => {
    const ids = buildProviderOptions({
      oauthProviders: {
        dropbox: true,
        google: true,
        onedrive: true,
        sharepoint: true,
        outlook: true,
        hidrive: true,
        box: true,
      },
    }).map((option) => option.id);

    expect(ids).toEqual([
      'nextcloud',
      'opencloud',
      'seafile',
      'webdav',
      'magentacloud',
      'koofr',
      'smb',
      's3',
      'sftp',
      'ftp',
      'mega',
      'dropbox',
      'google',
      'onedrive',
      'microsoft365',
      'sharepoint',
      'hidrive',
      'box',
      'imap',
      'gmail',
      'outlook',
    ]);
  });

  it('categorizes storage and mail providers separately', () => {
    const options = buildProviderOptions({ oauthProviders: { outlook: true } });
    const mail = options.filter((o) => o.category === 'mail').map((o) => o.id);
    const storage = options.filter((o) => o.category === 'storage').map((o) => o.id);
    expect(mail).toEqual(['imap', 'gmail', 'outlook']);
    expect(storage).toContain('nextcloud');
    expect(storage).not.toContain('imap');
    expect(storage).not.toContain('gmail');
    expect(storage).not.toContain('outlook');
  });
});

describe('toBackendProvider', () => {
  it('maps microsoft365 to onedrive and preserves other provider ids', () => {
    expect(toBackendProvider('microsoft365')).toBe('onedrive');
    expect(toBackendProvider('nextcloud')).toBe('nextcloud');
    expect(toBackendProvider('immich')).toBe('immich');
  });
});
