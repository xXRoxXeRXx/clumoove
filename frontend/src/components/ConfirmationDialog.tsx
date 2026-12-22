import { useTranslation } from 'react-i18next';
import { AlertDialog } from '@astryxdesign/core/AlertDialog';

export interface ConfirmationDialogProps {
  isOpen: boolean;
  title: string;
  message: string;
  onConfirm: () => void;
  onCancel: () => void;
  confirmLabel?: string;
  cancelLabel?: string;
}

export function ConfirmationDialog({
  isOpen,
  title,
  message,
  onConfirm,
  onCancel,
  confirmLabel,
  cancelLabel,
}: ConfirmationDialogProps) {
  const { t } = useTranslation();

  return (
    <AlertDialog
      isOpen={isOpen}
      onOpenChange={(open) => {
        if (!open) onCancel();
      }}
      title={title}
      description={message}
      actionLabel={confirmLabel ?? t('common.confirm')}
      cancelLabel={cancelLabel ?? t('common.cancel')}
      actionVariant="destructive"
      onAction={onConfirm}
    />
  );
}
