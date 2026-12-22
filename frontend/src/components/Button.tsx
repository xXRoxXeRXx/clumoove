import {
  Children,
  Fragment,
  forwardRef,
  isValidElement,
  type ButtonHTMLAttributes,
  type ReactElement,
  type ReactNode,
} from 'react';
import { Button as AstryxButton, type ButtonVariant as AstryxButtonVariant } from '@astryxdesign/core/Button';

type ButtonVariant = 'primary' | 'secondary' | 'danger' | 'quiet' | 'icon';
type ButtonSize = 'sm' | 'md';

type ButtonBaseProps = ButtonHTMLAttributes<HTMLButtonElement> & {
  size?: ButtonSize;
  loading?: boolean;
  children: ReactNode;
};

type StandardButtonProps = ButtonBaseProps & {
  variant?: Exclude<ButtonVariant, 'icon'>;
  ariaLabel?: never;
};

type IconButtonProps = Omit<ButtonBaseProps, 'aria-label' | 'title'> & {
  variant: 'icon';
  /** Localized accessible name, forwarded to both aria-label and tooltip. */
  ariaLabel: string;
};

export type ButtonProps = StandardButtonProps | IconButtonProps;

const variantMap: Record<ButtonVariant, AstryxButtonVariant> = {
  primary: 'primary',
  secondary: 'secondary',
  danger: 'destructive',
  quiet: 'ghost',
  icon: 'secondary',
};

function flattenChildren(node: ReactNode): ReactNode[] {
  const out: ReactNode[] = [];
  Children.forEach(node, (child) => {
    if (child == null || typeof child === 'boolean') return;
    if (isValidElement<{ children?: ReactNode }>(child) && child.type === Fragment) {
      out.push(...flattenChildren(child.props.children));
      return;
    }
    if (Array.isArray(child)) {
      out.push(...flattenChildren(child));
      return;
    }
    if (typeof child === 'string' && child.trim() === '') return;
    out.push(child);
  });
  return out;
}

function extractText(node: ReactNode): string {
  if (node == null || typeof node === 'boolean') return '';
  if (typeof node === 'string' || typeof node === 'number') return String(node);
  if (Array.isArray(node)) return node.map(extractText).join(' ').replace(/\s+/g, ' ').trim();
  if (isValidElement<{ children?: ReactNode }>(node)) {
    return extractText(node.props.children);
  }
  return '';
}

function isPureIconNode(node: ReactNode): node is ReactElement {
  return isValidElement(node) && extractText(node) === '';
}

export const Button = forwardRef<HTMLButtonElement, ButtonProps>(
  function Button(allProps, ref) {
    const {
      variant = 'secondary',
      size = 'md',
      loading = false,
      disabled,
      className = '',
      children,
      type = 'button',
      ariaLabel,
      onClick,
      id,
      name,
      value,
      form,
      style,
      tabIndex,
      role,
      ...rest
    } = allProps;

    const nativeTitle = 'title' in allProps ? allProps.title : undefined;
    const nativeAriaLabel = 'aria-label' in allProps ? allProps['aria-label'] : undefined;

    const isIcon = variant === 'icon';

    let leadingIcon: ReactNode = isIcon ? children : undefined;
    let trailingContent: ReactNode = undefined;
    let bodyContent: ReactNode = isIcon ? undefined : children;

    if (!isIcon) {
      const parts = flattenChildren(children);
      if (parts.length > 1 && isPureIconNode(parts[0])) {
        leadingIcon = parts[0];
        const remaining = parts.slice(1);
        if (remaining.length > 1 && isPureIconNode(remaining[remaining.length - 1])) {
          trailingContent = remaining[remaining.length - 1];
          const middle = remaining.slice(0, -1);
          bodyContent = middle.length === 1 ? middle[0] : (
            <span className="inline-flex items-center justify-center gap-1.5 whitespace-nowrap">{middle}</span>
          );
        } else {
          bodyContent = remaining.length === 1 ? remaining[0] : (
            <span className="inline-flex items-center justify-center gap-1.5 whitespace-nowrap">{remaining}</span>
          );
        }
      } else if (parts.length > 1 && isPureIconNode(parts[parts.length - 1])) {
        trailingContent = parts[parts.length - 1];
        const leading = parts.slice(0, -1);
        bodyContent = leading.length === 1 ? leading[0] : (
          <span className="inline-flex items-center justify-center gap-1.5 whitespace-nowrap">{leading}</span>
        );
      } else if (parts.length > 1) {
        bodyContent = (
          <span className="inline-flex items-center justify-center gap-1.5 whitespace-nowrap">{parts}</span>
        );
      }
    }

    const extractedText = extractText(children);
    const resolvedLabel =
      ariaLabel ??
      nativeAriaLabel ??
      (extractedText || nativeTitle || '');

    const extraProps = Object.fromEntries(
      Object.entries(rest).filter(([key]) => key.startsWith('aria-') || key.startsWith('data-')),
    );

    const needsShrinkZero = !/\b(shrink|flex-1|w-full)\b/.test(className);
    const mergedClassName = [needsShrinkZero ? 'shrink-0' : '', className].filter(Boolean).join(' ') || undefined;

    return (
      <AstryxButton
        ref={ref}
        {...extraProps}
        id={id}
        name={name}
        value={value}
        form={form}
        type={type}
        role={role}
        tabIndex={tabIndex}
        style={style}
        onClick={onClick}
        variant={variantMap[variant]}
        size={size}
        label={resolvedLabel}
        tooltip={isIcon ? ariaLabel : nativeTitle}
        isIconOnly={isIcon}
        icon={leadingIcon}
        endContent={trailingContent}
        isDisabled={Boolean(disabled)}
        isLoading={loading}
        className={mergedClassName}
      >
        {isIcon ? undefined : bodyContent}
      </AstryxButton>
    );
  },
);
