import { Spinner as AstryxSpinner } from '@astryxdesign/core/Spinner';

interface SpinnerProps {
  size?: 'xs' | 'sm' | 'md' | 'lg';
  label?: string;
  className?: string;
}

const sizeMap = {
  xs: 'sm',
  sm: 'sm',
  md: 'md',
  lg: 'lg',
} as const;

export function Spinner({ size = 'sm', label, className }: SpinnerProps) {
  return (
    <AstryxSpinner
      size={sizeMap[size]}
      aria-label={label}
      aria-hidden={label ? undefined : true}
      className={className}
    />
  );
}
