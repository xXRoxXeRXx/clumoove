import type React from 'react';
import { useTranslation } from 'react-i18next';
import { Card } from '@astryxdesign/core/Card';
import { ArrowLeftIcon as ArrowLeft, ArrowRightIcon as ArrowRight } from '../icons';
import { useFormat } from '../../utils/format';
import { Button } from '../Button';

export const LIMIT = 20;

export const inputCls = 'ui-input w-full px-3 py-2 text-sm font-sans';
export const selectCls = 'ui-input px-3 py-2 text-sm font-sans';

export type AdminMessage = { text: string; type: 'success' | 'error' } | null;

export function SectionCard({ icon: Icon, title, children }: {
  icon: React.ComponentType<{ className?: string }>;
  title: string;
  children: React.ReactNode;
}) {
  return (
    <Card padding={5}>
      <div className="space-y-5">
        <div className="flex items-center gap-2 pb-3 border-b border-[var(--color-border)]">
          <Icon className="h-4 w-4 text-[var(--color-text-secondary)]" />
          <h3 className="font-display font-semibold text-sm text-[var(--color-text-primary)]">{title}</h3>
        </div>
        {children}
      </div>
    </Card>
  );
}

export function Pager({ page, pages, onPage }: { page: number; pages: number; onPage: (p: number) => void }) {
  const { t } = useTranslation();
  const { formatNumber } = useFormat();

  return (
    <div className="flex items-center justify-between text-xs">
      <Button
        variant="icon"
        size="sm"
        ariaLabel={t('common.previousPage')}
        disabled={page <= 1}
        onClick={() => onPage(page - 1)}
      >
        <ArrowLeft className="w-4 h-4" />
      </Button>
      <span className="text-[var(--color-text-secondary)]">{formatNumber(page)} / {formatNumber(pages)}</span>
      <Button
        variant="icon"
        size="sm"
        ariaLabel={t('common.nextPage')}
        disabled={page >= pages}
        onClick={() => onPage(page + 1)}
      >
        <ArrowRight className="w-4 h-4" />
      </Button>
    </div>
  );
}
