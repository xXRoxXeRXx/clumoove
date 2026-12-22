import { Badge } from '@astryxdesign/core/Badge';
import { Card } from '@astryxdesign/core/Card';
import { CloudArrowDownIcon, CloudArrowUpIcon } from './icons';
import { SelectedPathsViewer } from './SelectedPathsViewer';
import { useTranslation } from 'react-i18next';

interface TransferEndpointsProps {
  sourceLabel: string;
  targetLabel: string;
  oauthLabel: string;
  sourceProvider: string;
  sourceUrl?: string;
  selectedPaths?: string[];
  targetProvider: string;
  targetUrl?: string;
  targetDir?: string;
}

export function TransferEndpoints({ sourceLabel, targetLabel, oauthLabel, sourceProvider, sourceUrl, selectedPaths, targetProvider, targetUrl, targetDir }: TransferEndpointsProps) {
  const { t } = useTranslation();
  return (
    <section className="grid grid-cols-1 gap-6 md:grid-cols-2" aria-label={`${sourceLabel} / ${targetLabel}`}>
      <Card padding={5}>
        <article className="space-y-4">
          <div className="flex items-center gap-2 border-b border-[var(--color-border)] pb-2.5">
            <CloudArrowDownIcon className="h-4 w-4 text-[var(--color-text-secondary)]" aria-hidden="true" />
            <h3 className="font-display text-xs font-semibold uppercase tracking-wider text-[var(--color-text-primary)]">{sourceLabel}</h3>
          </div>
          <div className="space-y-2">
            <div className="text-sm font-semibold capitalize text-[var(--color-text-primary)]">{sourceProvider || t('common.unspecified')}</div>
            <div className="break-all text-xs leading-normal text-[var(--color-text-secondary)]">{sourceUrl || oauthLabel}</div>
            <SelectedPathsViewer paths={selectedPaths} />
          </div>
        </article>
      </Card>
      <Card padding={5}>
        <article className="space-y-4">
          <div className="flex items-center gap-2 border-b border-[var(--color-border)] pb-2.5">
            <CloudArrowUpIcon className="h-4 w-4 text-[var(--color-text-secondary)]" aria-hidden="true" />
            <h3 className="font-display text-xs font-semibold uppercase tracking-wider text-[var(--color-text-primary)]">{targetLabel}</h3>
          </div>
          <div className="space-y-2">
            <div className="text-sm font-semibold capitalize text-[var(--color-text-primary)]">{targetProvider || t('common.unspecified')}</div>
            <div className="break-all text-xs leading-normal text-[var(--color-text-secondary)]">{targetUrl || oauthLabel}</div>
            <Badge variant="neutral" label={targetDir || '/'} />
          </div>
        </article>
      </Card>
    </section>
  );
}
