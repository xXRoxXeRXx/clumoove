import type { ReactNode } from 'react';
import { Badge } from '@astryxdesign/core/Badge';
import { Card } from '@astryxdesign/core/Card';
import { ArrowsRightLeftIcon, ChartBarIcon } from './icons';

interface ActiveTransfersPanelProps {
  title: string;
  activeFiles?: string[] | null;
  runningLabel: string;
  emptyLabel: string;
}

export function ActiveTransfersPanel({ title, activeFiles, runningLabel, emptyLabel }: ActiveTransfersPanelProps) {
  const files = activeFiles ?? [];

  return (
    <Card padding={5}>
      <section className="space-y-4" aria-label={title}>
        <div className="flex items-center gap-2 border-b border-[var(--color-border)] pb-2.5">
          <ArrowsRightLeftIcon className="h-4 w-4 text-[var(--color-text-secondary)]" />
          <h3 className="font-display text-xs font-semibold uppercase tracking-wider text-[var(--color-text-primary)]">{title}</h3>
        </div>
        {files.length ? (
          <div className="max-h-[465px] space-y-2 overflow-y-auto pr-1">
            {files.map((file) => (
              <div key={file} className="flex min-w-0 items-center justify-between rounded-[var(--radius-element)] bg-[var(--color-background-muted)] px-3.5 py-2.5 text-xs text-[var(--color-text-secondary)]">
                <span className="truncate pr-4" title={file}>{file.split('/').pop() || file}</span>
                <Badge variant="success" label={runningLabel} className="shrink-0 animate-pulse" />
              </div>
            ))}
          </div>
        ) : (
          <p className="py-4 text-xs text-[var(--color-text-secondary)]">{emptyLabel}</p>
        )}
      </section>
    </Card>
  );
}

interface TransferStatusPanelProps {
  title: string;
  rows?: Array<{ label: string; value: string | number; tone?: 'default' | 'success' | 'error' }>;
  children?: ReactNode;
}

export function TransferStatusPanel({ title, rows, children }: TransferStatusPanelProps) {
  const colors = {
    default: 'text-[var(--color-text-primary)]',
    success: 'text-[var(--color-text-success)]',
    error: 'text-[var(--color-text-error)]',
  };

  return (
    <Card padding={5}>
      <section className="space-y-4" aria-label={title}>
        <div className="flex items-center gap-2 border-b border-[var(--color-border)] pb-2.5">
          <ChartBarIcon className="h-4 w-4 text-[var(--color-text-secondary)]" />
          <h3 className="font-display text-xs font-semibold uppercase tracking-wider text-[var(--color-text-primary)]">{title}</h3>
        </div>
        {children ?? (
          <div className="space-y-2 text-xs text-[var(--color-text-secondary)]">
            {rows?.map((row, index) => (
              <div key={row.label} className={`flex items-center justify-between py-1.5 ${index < rows.length - 1 ? 'border-b border-[var(--color-border)]' : ''}`}>
                <span>{row.label}</span>
                <span className={`font-semibold ${colors[row.tone ?? 'default']}`}>{row.value}</span>
              </div>
            ))}
          </div>
        )}
      </section>
    </Card>
  );
}
