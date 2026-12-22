export const inputCls = 'ui-input w-full px-4 py-2.5 text-sm font-sans';
export const sectionTitleCls = 'font-display font-semibold text-sm text-[var(--color-text-primary)]';

export interface SettingsUser {
  id?: string;
  email?: string;
  display_name?: string;
  role?: string;
  avatar?: string;
}

export type SettingsTab = 'account' | 'connections' | 'appearance' | 'notifications' | 'about';
