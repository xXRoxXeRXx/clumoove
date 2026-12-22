import { Badge as AstryxBadge, type BadgeVariant as AstryxBadgeVariant } from '@astryxdesign/core/Badge';

export type BadgeVariant = 'success' | 'error' | 'warning' | 'info' | 'muted';

const variantMap: Record<BadgeVariant, AstryxBadgeVariant> = {
  success: 'success',
  error: 'error',
  warning: 'warning',
  info: 'info',
  muted: 'neutral',
};

export interface BadgeProps {
  variant: BadgeVariant;
  pulse?: boolean;
  label: string;
  size?: 'sm' | 'md';
}

/** A compact, semantic label for non-interactive status or metadata. */
export function Badge({ variant, pulse, label }: BadgeProps) {
  return (
    <AstryxBadge
      variant={variantMap[variant]}
      label={label}
      className={pulse ? 'animate-pulse' : undefined}
    />
  );
}
