import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';

type StatusBannersProps = {
  /** Translated error to announce; nothing is shown while empty. */
  error: string;
  /** The requested folder was unavailable and the root was opened instead. */
  pathFallback: boolean;
};

/** Screen-level alert and notice lines above the browser. */
export function StatusBanners({ error, pathFallback }: StatusBannersProps) {
  const { t } = useTranslation();
  return (
    <>
      {error && (
        <div role="alert">
          <Banner status="error" title={error} />
        </div>
      )}
      {pathFallback && (
        <div role="status">
          <Banner status="info" title={t('files.pathFallback')} />
        </div>
      )}
    </>
  );
}
