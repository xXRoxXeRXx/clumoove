import { useTranslation } from 'react-i18next';
import { Card } from '@astryxdesign/core/Card';
import { ArrowPathIcon as RefreshCw } from '../icons';
import { Button } from '../Button';

export interface OAuthConnectFieldsProps {
  provider: string;
  oauthUser: string;
  connected: boolean;
  onConnect: () => void;
  onDisconnect: () => void;
}

/** Renders the OAuth connect button or connected-account card for a provider. */
export function OAuthConnectFields({
  provider,
  oauthUser,
  connected,
  onConnect,
  onDisconnect,
}: OAuthConnectFieldsProps) {
  const { t } = useTranslation();

  const providerName = t(`connect.providerName.${provider}`, { defaultValue: provider });
  const connectLabel = t(`connect.${provider}Connect`, {
    defaultValue: t('connect.oauthConnection', { provider: providerName }),
  });
  const accountLabel = t(`connect.${provider}Account`, {
    defaultValue: t('connect.oauthAccount', { provider: providerName }),
  });

  return (
    <div className="py-2 space-y-1">
      <p className="ui-field-label mb-2">
        {connectLabel}
      </p>
      {connected ? (
        <Card variant="green" padding={4}>
          <div className="flex items-center justify-between gap-3">
            <div className="truncate pr-2">
              <p className="font-semibold text-xs text-[var(--color-text-success)]">
                {t('connect.connectedAs')}
              </p>
              <p className="text-xs font-medium text-[var(--color-text-primary)] truncate">
                {oauthUser || accountLabel}
              </p>
            </div>
            <Button variant="secondary" size="sm" onClick={onDisconnect}>
              {t('connect.disconnect')}
            </Button>
          </div>
        </Card>
      ) : (
        <Button variant="primary" onClick={onConnect} className="w-full">
          <RefreshCw className="w-4 h-4" />
          <span>{t('connect.oauthConnect', { provider: providerName })}</span>
        </Button>
      )}
    </div>
  );
}
