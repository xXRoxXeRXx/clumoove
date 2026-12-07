import { createContext } from 'react';

export interface ConfirmOptions {
  title?: string;
  message: string;
  confirmLabel?: string;
  cancelLabel?: string;
}

/**
 * Opens a confirmation dialog. Each returned promise resolves exactly once:
 * `true` when confirmed, or `false` when dismissed, replaced, or unmounted.
 */
export type ConfirmFn = (options: ConfirmOptions) => Promise<boolean>;

export interface ConfirmationContextValue {
  confirm: ConfirmFn;
  /** Resolve any open confirm as cancelled (e.g. on navigation). */
  dismiss: () => void;
}

export const ConfirmationContext = createContext<ConfirmationContextValue | undefined>(undefined);
