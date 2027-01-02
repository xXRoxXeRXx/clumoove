import React from 'react';
import {
  SiNextcloud,
  SiDropbox,
  SiGmail,
  SiGoogledrive,
  SiDeutschetelekom,
  SiImmich,
  SiMega,
  SiOwncloud,
  SiSeafile,
  SiBox,
} from 'react-icons/si';
import { BiLogoAws } from 'react-icons/bi';
import { FiHardDrive } from 'react-icons/fi';
import { ImOnedrive } from 'react-icons/im';
import {
  CircleStackIcon,
  CloudIcon,
  CommandLineIcon,
  EnvelopeIcon,
  GlobeAltIcon,
  LockClosedIcon,
  ServerStackIcon,
} from '@heroicons/react/24/outline';

interface ProviderIconProps {
  provider: string;
  className?: string;
}

export const ProviderIcon: React.FC<ProviderIconProps> = ({ provider, className = 'w-6 h-6' }) => {
  const p = provider.toLowerCase();
  const iconCls = `${className}${className.includes('text-') ? '' : ' text-[var(--color-text-secondary)]'}`;

  switch (p) {
    case 'nextcloud':
      return <SiNextcloud className={iconCls} aria-hidden="true" />;

    case 'seafile':
      return <SiSeafile className={iconCls} aria-hidden="true" />;

    case 'opencloud':
      return <SiOwncloud className={iconCls} aria-hidden="true" />;

    case 'dropbox':
      return <SiDropbox className={iconCls} aria-hidden="true" />;

    case 'box':
      return <SiBox className={iconCls} aria-hidden="true" />;

    case 'google':
      return <SiGoogledrive className={iconCls} aria-hidden="true" />;

    case 'onedrive':
      return <ImOnedrive className={iconCls} aria-hidden="true" />;

    case 'microsoft365':
      return (
        <svg viewBox="0 0 24 24" fill="currentColor" className={iconCls} aria-hidden="true">
          <rect x="3" y="3" width="8.25" height="8.25" rx="1" />
          <rect x="12.75" y="3" width="8.25" height="8.25" rx="1" opacity="0.8" />
          <rect x="3" y="12.75" width="8.25" height="8.25" rx="1" opacity="0.65" />
          <rect x="12.75" y="12.75" width="8.25" height="8.25" rx="1" opacity="0.9" />
        </svg>
      );

    case 'sharepoint':
      return (
        <svg viewBox="0 0 24 24" fill="currentColor" className={iconCls} aria-hidden="true">
          <circle cx="14.5" cy="7.5" r="4.5" opacity="0.55" />
          <circle cx="16.5" cy="14" r="3.5" opacity="0.75" />
          <circle cx="11.5" cy="17.5" r="3" opacity="0.45" />
          <rect x="2.5" y="6.5" width="11" height="11" rx="2" />
          <path
            d="M8.1 14.9c-1.15 0-2.05-.34-2.58-.84l.65-1.1c.46.4 1.13.68 1.86.68.78 0 1.24-.3 1.24-.78 0-.49-.42-.72-1.41-.98-1.35-.35-2.16-.87-2.16-2.01 0-1.18.96-1.99 2.45-1.99.96 0 1.72.26 2.26.67l-.6 1.09c-.46-.34-1.02-.52-1.6-.52-.69 0-1.1.29-1.1.73 0 .45.38.68 1.4.95 1.37.36 2.17.91 2.17 2.02 0 1.26-.98 2.08-2.58 2.08Z"
            fill="var(--color-bg-primary, #ffffff)"
          />
        </svg>
      );

    case 's3':
      return <BiLogoAws className={iconCls} aria-hidden="true" />;

    case 'smb':
      return <ServerStackIcon className={iconCls} aria-hidden="true" />;

    case 'sftp':
      return <CommandLineIcon className={iconCls} aria-hidden="true" />;

    case 'ftp':
      return <LockClosedIcon className={iconCls} aria-hidden="true" />;

    case 'immich':
      return <SiImmich className={iconCls} aria-hidden="true" />;

    case 'magentacloud':
      return <SiDeutschetelekom className={iconCls} aria-hidden="true" />;

    case 'koofr':
      return <CloudIcon className={iconCls} aria-hidden="true" />;

    case 'hidrive':
      return <CloudIcon className={iconCls} aria-hidden="true" />;

    case 'webdav':
      return <GlobeAltIcon className={iconCls} aria-hidden="true" />;

    case 'mega':
      return <SiMega className={iconCls} aria-hidden="true" />;

    case 'local':
      return <FiHardDrive className={iconCls} aria-hidden="true" />;

    case 'imap':
    case 'outlook':
      return <EnvelopeIcon className={iconCls} aria-hidden="true" />;

    case 'gmail':
      return <SiGmail className={iconCls} aria-hidden="true" />;

    default:
      return <CircleStackIcon className={iconCls} aria-hidden="true" />;
  }
};
