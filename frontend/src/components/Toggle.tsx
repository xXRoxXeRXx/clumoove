import { Switch } from '@astryxdesign/core/Switch';

interface ToggleProps {
  id?: string;
  checked: boolean;
  disabled?: boolean;
  onChange: (value: boolean) => void;
  label: string;
  hideLabel?: boolean;
  className?: string;
}

export function Toggle({
  id,
  checked,
  disabled,
  onChange,
  label,
  hideLabel = false,
  className = '',
}: ToggleProps) {
  return (
    <Switch
      id={id}
      label={label}
      value={checked}
      isDisabled={disabled}
      isLabelHidden={hideLabel}
      onChange={(nextChecked) => onChange(nextChecked)}
      className={className || undefined}
    />
  );
}
