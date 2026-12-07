export const cardCls = 'ui-card p-6 space-y-5';
export const inputCls = 'ui-input w-full px-4 py-2.5 text-sm font-sans';
export const primaryBtnCls = 'ui-button-primary py-2.5 text-xs font-bold font-mono disabled:opacity-50 disabled:cursor-not-allowed';
export const secondaryBtnCls = 'ui-button-secondary px-4 py-2.5 text-xs font-bold font-mono';
export const sectionTitleCls = 'font-display font-semibold text-sm text-[var(--color-text-primary)]';

export interface SettingsUser {
  id?: string;
  email?: string;
  display_name?: string;
  role?: string;
  avatar?: string;
}

export type SettingsTab = 'account' | 'connections' | 'appearance' | 'notifications' | 'about';
