import type { ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';
import { Dialog, DialogHeader } from '@astryxdesign/core/Dialog';
import { Button } from './Button';

interface PassphraseFormProps {
  title: string;
  submitLabel: string;
  busy: boolean;
  canSubmit: boolean;
  error: string;
  onSubmit: () => void;
  onClose: () => void;
  children: ReactNode;
}

/** Dialog with a form that sends a passphrase. It stays open while the request runs. */
export function PassphraseForm({ title, submitLabel, busy, canSubmit, error, onSubmit, onClose, children }: PassphraseFormProps) {
  const { t } = useTranslation();
  // The outcome of a running request must not go unseen.
  const close = () => { if (!busy) onClose(); };
  return (
    <Dialog isOpen onOpenChange={(open) => { if (!open) close(); }} purpose="form" width={448} maxHeight="90dvh" padding={0}>
      <form
        className="flex max-h-[90dvh] flex-col overflow-hidden"
        onSubmit={(event) => {
          event.preventDefault();
          if (canSubmit && !busy) onSubmit();
        }}
      >
        <DialogHeader title={title} onOpenChange={(open) => { if (!open) close(); }} hasDivider className="shrink-0 p-4" />
        <div className="flex-1 space-y-4 overflow-y-auto p-4">
          {error && <div role="alert"><Banner status="error" title={error} /></div>}
          {children}
        </div>
        <div className="flex items-center justify-end gap-3 border-t border-[var(--color-border)] p-4">
          <Button variant="secondary" size="sm" onClick={close} disabled={busy}>{t('common.cancel')}</Button>
          <Button type="submit" variant="primary" size="sm" loading={busy} disabled={!canSubmit}>{submitLabel}</Button>
        </div>
      </form>
    </Dialog>
  );
}
