import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';

type BatchSummaryBannerProps = {
  summary: { success: number; failed: number };
  onDismiss: () => void;
};

/** Dismissible status line with the outcome of the last batch operation. */
export function BatchSummaryBanner({ summary, onDismiss }: BatchSummaryBannerProps) {
  const { t } = useTranslation();
  return (
    <div className="mx-3 mt-3" role="status">
      <Banner
        status={summary.failed > 0 ? 'warning' : 'success'}
        title={t('files.batchResultSummary', summary)}
        isDismissable
        dismissLabel={t('common.cancel')}
        onDismiss={onDismiss}
      />
    </div>
  );
}
