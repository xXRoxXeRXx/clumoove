import { useId, type ReactNode } from 'react';
import { Tab, TabList } from '@astryxdesign/core/TabList';

export interface TabItem<T extends string> {
  value: T;
  label: ReactNode;
}

interface TabsProps<T extends string> {
  label: string;
  items: readonly TabItem<T>[];
  value: T;
  onChange: (value: T) => void;
  className?: string;
  children: ReactNode;
}

/** Controlled tabs built on Astryx TabList with full keyboard navigation. */
export function Tabs<T extends string>({
  label,
  items,
  value,
  onChange,
  className = '',
  children,
}: TabsProps<T>) {
  const id = useId();

  return (
    <>
      <div className={className}>
        <TabList
          role="tablist"
          value={value}
          onChange={(next) => onChange(next as T)}
          hasDivider
          aria-label={label}
        >
          {items.map((item) => (
            <Tab
              key={item.value}
              id={`${id}-tab-${item.value}`}
              value={item.value}
              label={typeof item.label === 'string' ? item.label : String(item.value)}
              panelId={`${id}-panel-${item.value}`}
            />
          ))}
        </TabList>
      </div>
      <div
        id={`${id}-panel-${value}`}
        role="tabpanel"
        aria-labelledby={`${id}-tab-${value}`}
        tabIndex={0}
        className="ui-tabpanel focus:outline-none"
      >
        {children}
      </div>
    </>
  );
}
