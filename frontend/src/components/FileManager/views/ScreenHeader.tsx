import { useTranslation } from 'react-i18next';
import { ArrowLeftIcon, FolderIcon } from '../../icons';
import { Button } from '../../Button';

type ScreenHeaderProps = {
  /** Shows the back button when provided. */
  onBack?: () => void;
};

/** Page heading of the file manager with an optional back button. */
export function ScreenHeader({ onBack }: ScreenHeaderProps) {
  const { t } = useTranslation();
  return (
    <div className="flex items-center justify-between pb-4 border-b border-[var(--color-border)]">
      {onBack ? (
        <Button variant="secondary" onClick={onBack}>
          <ArrowLeftIcon className="w-4 h-4" aria-hidden="true" />
          {t('common.back')}
        </Button>
      ) : <div />}
      <div className="flex items-center gap-2">
        <FolderIcon className="w-5 h-5 text-[var(--color-text-primary)]" aria-hidden="true" />
        <h1 id="file-manager-title" className="font-display font-semibold text-xl text-[var(--color-text-primary)] leading-none">{t('files.title')}</h1>
      </div>
    </div>
  );
}
