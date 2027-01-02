export const inputCls = 'ui-input w-full px-3 py-2 text-sm font-sans';
export const labelCls = 'block text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest mb-2';
export const passwordAutoComplete = (editing: boolean) => (editing ? 'current-password' : 'new-password');
export const fieldId = (idPrefix: string, suffix: string) => `${idPrefix}-${suffix}`;
