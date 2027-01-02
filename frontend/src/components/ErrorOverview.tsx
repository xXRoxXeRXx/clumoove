import { useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Badge } from '@astryxdesign/core/Badge';
import { Card } from '@astryxdesign/core/Card';
import { useStoredError } from '../utils/apiError';
import { useFormat } from '../utils/format';
import { listErrors, type ErrorListItem } from '../api/errors';
import { Button } from './Button';
import { ExclamationTriangleIcon } from './icons';

interface ErrorOverviewProps {
  endpoint: string;
  refreshKey: number | string | null | undefined;
  onDownloadReport?: () => void;
}

const PAGE_SIZE = 20;

/** The path of a message consists of numbers, so show its folder and subject. */
function mailIdentity(item: ErrorListItem): { folder: string; subject: string } | null {
  const props = item.metadata?.custom_props;
  if (item.resource_type !== 'mails' || !props?.imap_folder) return null;
  return { folder: props.imap_folder, subject: props.mail_subject ?? '' };
}

export function ErrorOverview({ endpoint, refreshKey, onDownloadReport }: ErrorOverviewProps) {
  const [items, setItems] = useState<ErrorListItem[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(true);
  const [loadingMore, setLoadingMore] = useState(false);
  const [loadMoreError, setLoadMoreError] = useState(false);
  const requestGenerationRef = useRef(0);
  const { t } = useTranslation();
  const { formatDateTime, formatNumber } = useFormat();
  const translateStoredError = useStoredError();

  useEffect(() => {
    let cancelled = false;
    const requestGeneration = ++requestGenerationRef.current;
    void listErrors({ endpoint, limit: PAGE_SIZE, offset: 0 })
      .then((result) => {
        if (cancelled || requestGeneration !== requestGenerationRef.current) return;
        if (!result.ok) {
          setItems([]);
          setTotal(0);
          return;
        }
        setItems(result.data?.errors ?? []);
        setTotal(result.data?.total ?? 0);
      })
      .finally(() => {
        if (!cancelled && requestGeneration === requestGenerationRef.current) setLoading(false);
      });
    return () => {
      cancelled = true;
      requestGenerationRef.current += 1;
    };
  }, [endpoint, refreshKey]);

  const loadMore = async () => {
    const requestGeneration = requestGenerationRef.current;
    setLoadingMore(true);
    setLoadMoreError(false);
    try {
      const result = await listErrors({ endpoint, limit: PAGE_SIZE, offset: items.length });
      if (requestGeneration !== requestGenerationRef.current) return;
      if (!result.ok) {
        setLoadMoreError(true);
        return;
      }
      setItems((current) => [...current, ...(result.data?.errors ?? [])]);
      setTotal(result.data?.total ?? 0);
    } finally {
      if (requestGeneration === requestGenerationRef.current) setLoadingMore(false);
    }
  };

  if (loading || total === 0) return null;

  return (
    <Card variant="red" padding={0}>
      <section className="overflow-hidden">
        <div className="flex items-center justify-between gap-3 border-b border-[var(--color-border-red)] px-5 py-3.5">
          <div className="flex items-center gap-2">
            <ExclamationTriangleIcon className="h-4 w-4 text-[var(--color-text-error)]" aria-hidden="true" />
            <h3 className="font-display font-semibold text-xs text-[var(--color-text-error)] uppercase tracking-wider">
              {t('common.errorOverview')}
            </h3>
          </div>
          <div className="flex items-center gap-2">
            {onDownloadReport && (
              <Button variant="secondary" size="sm" onClick={onDownloadReport}>
                {t('sync.downloadReport')}
              </Button>
            )}
            <span aria-live="polite">
              <Badge variant="error" label={formatNumber(total)} />
            </span>
          </div>
        </div>

        <div className="m-4 overflow-x-auto rounded-[var(--radius-element)] border border-[var(--color-border-red)] bg-[var(--color-background-surface)]">
          <table className="ui-responsive-table w-full text-left text-xs">
            <thead className="bg-[var(--color-background-muted)] text-xs uppercase tracking-wider text-[var(--color-text-secondary)]">
              <tr>
                <th className="px-3 py-2.5 font-semibold">{t('common.errorPath')}</th>
                <th className="px-3 py-2.5 font-semibold">{t('common.errorType')}</th>
                <th className="px-3 py-2.5 font-semibold">{t('common.errorMessage')}</th>
                <th className="px-3 py-2.5 font-semibold whitespace-nowrap">{t('common.errorOccurredAt')}</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-[var(--color-border)]">
              {items.map((item) => {
                const mail = mailIdentity(item);
                return (
                <tr key={`${item.kind}-${item.id}`} className="transition-colors hover:bg-[var(--color-overlay-hover)]">
                  <td data-label={t('common.errorPath')} className="max-w-[220px] px-3 py-2.5 text-[var(--color-text-primary)] break-all">
                    {mail ? (
                      <>
                        <span className="block">{mail.subject || t('common.errorNoSubject')}</span>
                        <span className="block text-[var(--color-text-secondary)]">{mail.folder}</span>
                      </>
                    ) : item.path}
                  </td>
                  <td data-label={t('common.errorType')} className="px-3 py-2.5 whitespace-nowrap text-[var(--color-text-secondary)]">
                    {item.kind === 'indexing' ? t('common.errorTypeIndexing') : t('common.errorTypeTransfer')}
                    {item.attempts > 0 ? ` / ${t('common.errorAttempts', { count: item.attempts })}` : ''}
                  </td>
                  <td data-label={t('common.errorMessage')} className="max-w-[360px] px-3 py-2.5 text-[var(--color-text-error)] break-words">{item.error_message ? translateStoredError(item.error_message) : t('common.errorNoMessage')}</td>
                  <td data-label={t('common.errorOccurredAt')} className="px-3 py-2.5 whitespace-nowrap text-[var(--color-text-secondary)]">{formatDateTime(item.occurred_at)}</td>
                </tr>
                );
              })}
            </tbody>
          </table>
        </div>

        {items.length < total && (
          <div className="mx-4 mb-4">
            <Button variant="secondary" size="sm" loading={loadingMore} onClick={loadMore}>
              {loadingMore && `${t('common.loading')} `}
              {t('common.loadMoreErrors')}
            </Button>
          </div>
        )}
        {loadMoreError && <p className="mx-4 mb-4 text-xs text-[var(--color-text-error)]">{t('common.loadMoreErrorsFailed')}</p>}
      </section>
    </Card>
  );
}
