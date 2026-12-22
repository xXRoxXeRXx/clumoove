import type { ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { ArrowPathIcon, ArrowUpIcon, FolderPlusIcon, ListBulletIcon, Squares2X2Icon } from '../../icons';
import { Button } from '../../Button';
import type { FileManagerBreadcrumb } from '../fileManagerTypes';
import { Breadcrumbs } from './Breadcrumbs';
import { STICKY_TOOLBAR_CLASS } from './toolbarStyles';
import type { ViewMode } from './useViewMode';

type BrowseToolbarProps = {
  breadcrumbs: FileManagerBreadcrumb[];
  canGoUp: boolean;
  onUp: () => void;
  onNavigate: (index: number) => void;
  /** The upload picker, supplied by the composition module. */
  uploadSlot: ReactNode;
  newFolder: { disabled: boolean; unavailable: boolean; onClick: () => void };
  viewMode: ViewMode;
  onViewModeChange: (mode: ViewMode) => void;
  refresh: { disabled: boolean; onClick: () => void };
};

function ViewModeButton({ mode, active, label, onSelect, children }: { mode: ViewMode; active: boolean; label: string; onSelect: (mode: ViewMode) => void; children: ReactNode }) {
  return (
    <button
      type="button"
      onClick={() => onSelect(mode)}
      aria-pressed={active}
      aria-label={label}
      title={label}
      className={`ui-touch-target p-1.5 rounded-[var(--radius-inner)] transition-colors ${
        active ? 'bg-[var(--color-background-muted)] text-[var(--color-text-primary)]' : 'text-[var(--color-text-secondary)] hover:text-[var(--color-text-primary)]'
      }`}
    >
      {children}
    </button>
  );
}

/** Navigation, upload, new folder, view mode and refresh controls for the current folder. */
export function BrowseToolbar({ breadcrumbs, canGoUp, onUp, onNavigate, uploadSlot, newFolder, viewMode, onViewModeChange, refresh }: BrowseToolbarProps) {
  const { t } = useTranslation();
  return (
    <div className={`${STICKY_TOOLBAR_CLASS} gap-3 p-3`}>
      <div className="flex min-w-0 items-center gap-1.5 flex-1">
        <Button
          variant="icon"
          size="sm"
          ariaLabel={t('files.up')}
          disabled={!canGoUp}
          onClick={onUp}
        >
          <ArrowUpIcon className="h-4 w-4" aria-hidden="true" />
        </Button>
        <Breadcrumbs breadcrumbs={breadcrumbs} onNavigate={onNavigate} onUp={onUp} />
      </div>

      <div className="flex items-center gap-2 shrink-0">
        {uploadSlot}
        <Button
          variant="secondary"
          size="sm"
          disabled={newFolder.disabled}
          title={newFolder.unavailable ? t('files.mkdirUnavailable') : t('files.newFolder')}
          aria-label={t('files.newFolder')}
          onClick={newFolder.onClick}
        >
          <FolderPlusIcon className="h-4 w-4" aria-hidden="true" />
          <span className="hidden sm:inline">{t('files.newFolder')}</span>
        </Button>
        <div className="flex items-center rounded-[var(--radius-element)] border border-[var(--color-border)] bg-[var(--color-background-surface)] p-0.5" role="group" aria-label={t('files.viewMode')}>
          <ViewModeButton mode="list" active={viewMode === 'list'} label={t('files.viewList')} onSelect={onViewModeChange}>
            <ListBulletIcon className="h-4 w-4" aria-hidden="true" />
          </ViewModeButton>
          <ViewModeButton mode="grid" active={viewMode === 'grid'} label={t('files.viewGrid')} onSelect={onViewModeChange}>
            <Squares2X2Icon className="h-4 w-4" aria-hidden="true" />
          </ViewModeButton>
        </div>
        <Button
          variant="icon"
          size="sm"
          ariaLabel={t('files.refresh')}
          disabled={refresh.disabled}
          onClick={refresh.onClick}
        >
          <ArrowPathIcon className="h-4 w-4" aria-hidden="true" />
        </Button>
      </div>
    </div>
  );
}
