import { ProgressBar as AstryxProgressBar } from '@astryxdesign/core/ProgressBar';

interface ProgressBarProps {
  value: number;
  label: string;
  valueText?: string;
  status?: string;
  className?: string;
  indicatorClassName?: string;
}

function resolveVariant(indicatorClassName: string): 'accent' | 'success' | 'warning' | 'error' {
  if (indicatorClassName.includes('success')) return 'success';
  if (indicatorClassName.includes('warning')) return 'warning';
  if (indicatorClassName.includes('error') || indicatorClassName.includes('danger')) return 'error';
  return 'accent';
}

/** A bounded progressbar that announces its name and current value to assistive tech. */
export function ProgressBar({
  value,
  label,
  valueText,
  status,
  className = '',
  indicatorClassName = '',
}: ProgressBarProps) {
  const clampedValue = Math.min(100, Math.max(0, Number.isFinite(value) ? value : 0));
  const accessibleValue = valueText ?? `${Math.round(clampedValue)}%`;

  return (
    <div className={className}>
      <AstryxProgressBar
        label={label}
        isLabelHidden
        value={Math.round(clampedValue)}
        max={100}
        variant={resolveVariant(indicatorClassName)}
        formatValueLabel={() => accessibleValue}
        aria-valuetext={accessibleValue}
      />
      {status && <span className="sr-only" aria-live="polite">{status}</span>}
    </div>
  );
}
