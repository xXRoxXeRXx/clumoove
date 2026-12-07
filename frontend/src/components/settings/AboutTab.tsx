import { useTranslation } from 'react-i18next';
import { InformationCircleIcon as Info } from '../icons';
import { cardCls, sectionTitleCls } from './shared';

export function AboutTab() {
  const { t } = useTranslation();

  return (
    <div className="grid md:grid-cols-2 gap-6">
      <div className={cardCls}>
        <div className="flex items-center gap-2 pb-3 border-b border-[var(--color-border-light)]">
          <Info className="w-4 h-4 text-[var(--color-text-muted)]" aria-hidden="true" />
          <h3 className={sectionTitleCls}>{t('settings.about')}</h3>
        </div>
        <div className="flex items-center justify-between">
          <span className="text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono">
            {t('settings.name')}
          </span>
          <span className="text-sm font-mono text-[var(--color-text-primary)]">{t('settings.appName')}</span>
        </div>
        <div className="flex items-center justify-between">
          <span className="text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono">
            {t('settings.version')}
          </span>
          <span className="text-sm font-mono text-[var(--color-text-primary)]">v{__APP_VERSION__}</span>
        </div>
        <div className="flex items-center justify-between">
          <span className="text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono">
            {t('settings.license')}
          </span>
          <span className="text-sm font-mono text-[var(--color-text-primary)]">{t('settings.licenseName')}</span>
        </div>
        <div className="flex items-center justify-between">
          <span className="text-[10px] font-bold text-[var(--color-text-muted)] uppercase tracking-widest font-mono">
            {t('settings.source')}
          </span>
          <a
            href="https://github.com/xXRoxXeRXx/clumoove"
            target="_blank"
            rel="noopener noreferrer"
            className="text-sm font-mono text-[var(--color-text-primary)] hover:underline"
          >
            github.com/xXRoxXeRXx/clumoove
          </a>
        </div>
      </div>
    </div>
  );
}
