import type React from 'react';
import { useTranslation } from 'react-i18next';
import { ArrowLeftIcon as ArrowLeft, ArrowRightIcon as ArrowRight } from '../icons';
import { useFormat } from '../../utils/format';

export const LIMIT = 20;

export const inputCls = 'ui-input w-full px-3 py-2 text-sm font-sans';
export const selectCls = 'ui-input px-3 py-2 text-sm font-sans';
export const primaryBtnCls = 'ui-button-primary px-3 py-2 text-sm font-medium';
export const secondaryBtnCls = 'ui-button-secondary px-3 py-2 text-sm';

export type AdminMessage = { text: string; type: 'success' | 'error' } | null;

export function SectionCard({ icon: Icon, title, children }: {
  icon: React.ComponentType<{ className?: string }>;
  title: string;
  children: React.ReactNode;
}) {
  return (
    <div className="ui-card p-5 space-y-5">
      <div className="flex items-center gap-2 pb-3 border-b border-[var(--color-border-light)]">
        <Icon className="h-4 w-4 text-[var(--color-text-muted)]" />
        <h3 className="font-display font-semibold text-sm text-[var(--color-text-primary)]">{title}</h3>
      </div>
      {children}
    </div>
  );
}

export function Pager({ page, pages, onPage }: { page: number; pages: number; onPage: (p: number) => void }) {
  const { t } = useTranslation();
  const { formatNumber } = useFormat();

  return (
    <div className="flex items-center justify-between text-xs">
      <button
        type="button"
        aria-label={t('common.previousPage')}
        title={t('common.previousPage')}
        disabled={page <= 1}
        onClick={() => onPage(page - 1)}
        className="ui-button-secondary px-3 py-1.5 disabled:opacity-40 hover:bg-[var(--color-bg-tertiary)] transition-colors"
      >
        <ArrowLeft className="w-4 h-4" />
      </button>
      <span className="text-[var(--color-text-muted)] font-mono">{formatNumber(page)} / {formatNumber(pages)}</span>
      <button
        type="button"
        aria-label={t('common.nextPage')}
        title={t('common.nextPage')}
        disabled={page >= pages}
        onClick={() => onPage(page + 1)}
        className="ui-button-secondary px-3 py-1.5 disabled:opacity-40 hover:bg-[var(--color-bg-tertiary)] transition-colors"
      >
        <ArrowRight className="w-4 h-4" />
      </button>
    </div>
  );
}
