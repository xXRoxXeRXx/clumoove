import { Card } from '@astryxdesign/core/Card';
import { ProgressBar } from './ProgressBar';

interface TransferProgressProps {
  progress: number;
  rate: string;
  transferred: string;
  remaining: string;
  labels: {
    progress: string;
    transferRate: string;
    transferred: string;
    remaining: string;
  };
}

export function TransferProgress({ progress, rate, transferred, remaining, labels }: TransferProgressProps) {
  return (
    <Card padding={6}>
      <section className="flex flex-col" aria-label={labels.progress}>
        <div className="mb-6 flex items-end justify-between border-b border-[var(--color-border)] pb-4" aria-live="polite" aria-atomic="true">
          <div>
            <span className="text-xs font-medium text-[var(--color-text-secondary)]">{labels.progress}</span>
            <h3 className="mt-1 font-display text-5xl font-semibold leading-none text-[var(--color-text-primary)]">{progress}%</h3>
          </div>
          <div className="flex flex-col items-end text-right">
            <span className="text-xs font-medium text-[var(--color-text-secondary)]">{labels.transferRate}</span>
            <p className="mt-1 text-base font-semibold text-[var(--color-text-success)]">{rate}</p>
          </div>
        </div>
        <ProgressBar value={progress} label={labels.progress} valueText={`${Math.round(progress)}%`} className="mb-6" />
        <div className="grid grid-cols-2 gap-4 text-xs text-[var(--color-text-secondary)]">
          <span>{labels.transferred}: <strong className="text-[var(--color-text-primary)]">{transferred}</strong></span>
          <span className="text-right">{labels.remaining}: <strong className="text-[var(--color-text-primary)]">{remaining}</strong></span>
        </div>
      </section>
    </Card>
  );
}
