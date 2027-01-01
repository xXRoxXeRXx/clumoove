import { type KeyboardEvent, useId, useRef } from 'react';
import { useTranslation } from 'react-i18next';
import { ProviderIcon } from './ProviderIcon';
import type { ProviderCategory } from './providerOptions';

export interface ProviderSelectorOption<T extends string = string> {
  id: T;
  name: string;
  category?: ProviderCategory;
}

export interface ProviderSelectorProps<T extends string = string> {
  providers: ProviderSelectorOption<T>[];
  selectedProvider: T;
  onSelectProvider: (id: T) => void;
  label: string;
}

export function ProviderSelector<T extends string = string>({
  providers,
  selectedProvider,
  onSelectProvider,
  label,
}: ProviderSelectorProps<T>) {
  const { t } = useTranslation();
  const labelId = useId();
  const optionRefs = useRef<Array<HTMLButtonElement | null>>([]);

  const selectProviderFromKeyboard = (event: KeyboardEvent<HTMLButtonElement>, index: number) => {
    let nextIndex: number | null = null;
    if (event.key === 'ArrowLeft' || event.key === 'ArrowUp') {
      nextIndex = (index - 1 + providers.length) % providers.length;
    } else if (event.key === 'ArrowRight' || event.key === 'ArrowDown') {
      nextIndex = (index + 1) % providers.length;
    } else if (event.key === 'Home') {
      nextIndex = 0;
    } else if (event.key === 'End') {
      nextIndex = providers.length - 1;
    }
    if (nextIndex === null) return;

    event.preventDefault();
    onSelectProvider(providers[nextIndex].id);
    optionRefs.current[nextIndex]?.focus();
  };

  const indexed = providers.map((provider, index) => ({ provider, index }));
  const storageItems = indexed.filter(({ provider }) => provider.category !== 'mail');
  const mailItems = indexed.filter(({ provider }) => provider.category === 'mail');
  const showGroups = storageItems.length > 0 && mailItems.length > 0;

  const groups = showGroups
    ? [
        { key: 'storage', title: t('connect.providerGroup.storage'), items: storageItems },
        { key: 'mail', title: t('connect.providerGroup.mail'), items: mailItems },
      ]
    : [{ key: 'all', title: null, items: indexed }];

  return (
    <div className="space-y-3">
      <div id={labelId} className="block text-xs font-bold text-[var(--color-text-muted)] uppercase tracking-wider">
        {label}
      </div>
      <div role="radiogroup" aria-labelledby={labelId} className="space-y-4">
        {groups.map((group) => (
          <div key={group.key} className="space-y-2">
            {group.title && (
              <div className="text-[11px] font-semibold uppercase tracking-wider text-[var(--color-text-secondary)]">
                {group.title}
              </div>
            )}
            <div className="grid grid-cols-3 gap-2.5">
              {group.items.map(({ provider: p, index }) => {
                const isSelected = selectedProvider === p.id;
                return (
                  <button
                    key={p.id}
                    type="button"
                    ref={(element) => { optionRefs.current[index] = element; }}
                    onClick={() => onSelectProvider(p.id)}
                    onKeyDown={(event) => selectProviderFromKeyboard(event, index)}
                    role="radio"
                    aria-checked={isSelected}
                    tabIndex={isSelected ? 0 : -1}
                    className={`flex flex-col items-center justify-center text-center gap-2 p-3.5 rounded-xl border-2 transition-all cursor-pointer ${
                      isSelected
                        ? 'border-[var(--color-text-primary)] bg-[var(--color-bg-tertiary)]'
                        : 'border-[var(--color-border)] bg-[var(--color-bg-secondary)]/50 hover:border-[var(--color-text-muted)] hover:bg-[var(--color-bg-tertiary)]'
                    }`}
                  >
                    <div className="p-1 rounded-md">
                      <ProviderIcon provider={p.id} className="w-6 h-6" />
                    </div>
                    <span
                      className={`text-xs font-bold truncate max-w-full ${
                        isSelected ? 'text-[var(--color-text-primary)]' : 'text-[var(--color-text-secondary)]'
                      }`}
                    >
                      {p.name}
                    </span>
                  </button>
                );
              })}
            </div>
          </div>
        ))}
      </div>
    </div>
  );
}
