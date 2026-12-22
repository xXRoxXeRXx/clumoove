import { useTranslation } from 'react-i18next';
import { Card } from '@astryxdesign/core/Card';
import {
  ComputerDesktopIcon as Monitor,
  MoonIcon as Moon,
  SunIcon as Sun,
  SwatchIcon as Palette,
} from '../icons';
import { useThemeContext } from '../../contexts/useThemeContext';
import { sectionTitleCls } from './shared';

export function AppearanceTab() {
  const { t } = useTranslation();
  const { preference, setPreference, systemTheme } = useThemeContext();

  const optionCls = (selected: boolean) =>
    `flex flex-col items-center gap-2 p-4 rounded-[var(--radius-container)] border-2 transition-all cursor-pointer ${
      selected
        ? 'border-[var(--color-text-primary)] bg-[var(--color-background-muted)]'
        : 'border-[var(--color-border)] bg-[var(--color-background-surface)] hover:bg-[var(--color-overlay-hover)]'
    }`;

  return (
    <div className="grid md:grid-cols-2 gap-6">
      <Card padding={6}>
        <div className="space-y-5">
          <div className="flex items-center gap-2 pb-3 border-b border-[var(--color-border)]">
            <Palette className="w-4 h-4 text-[var(--color-text-secondary)]" aria-hidden="true" />
            <h3 className={sectionTitleCls}>{t('settings.appearance')}</h3>
          </div>

          <p className="text-xs text-[var(--color-text-secondary)] leading-relaxed">
            {t('settings.appearanceHint')}
          </p>

          <div className="grid grid-cols-3 gap-3" role="group" aria-label={t('settings.appearance')}>
            <button
              type="button"
              onClick={() => setPreference('light')}
              aria-pressed={preference === 'light'}
              className={optionCls(preference === 'light')}
            >
              <Sun className={`w-6 h-6 ${preference === 'light' ? 'text-[var(--color-text-primary)]' : 'text-[var(--color-text-secondary)]'}`} aria-hidden="true" />
              <span className={`text-xs font-semibold ${preference === 'light' ? 'text-[var(--color-text-primary)]' : 'text-[var(--color-text-secondary)]'}`}>
                {t('settings.light')}
              </span>
            </button>

            <button
              type="button"
              onClick={() => setPreference('dark')}
              aria-pressed={preference === 'dark'}
              className={optionCls(preference === 'dark')}
            >
              <Moon className={`w-6 h-6 ${preference === 'dark' ? 'text-[var(--color-text-primary)]' : 'text-[var(--color-text-secondary)]'}`} aria-hidden="true" />
              <span className={`text-xs font-semibold ${preference === 'dark' ? 'text-[var(--color-text-primary)]' : 'text-[var(--color-text-secondary)]'}`}>
                {t('settings.dark')}
              </span>
            </button>

            <button
              type="button"
              onClick={() => setPreference('auto')}
              aria-pressed={preference === 'auto'}
              className={optionCls(preference === 'auto')}
            >
              <Monitor className={`w-6 h-6 ${preference === 'auto' ? 'text-[var(--color-text-primary)]' : 'text-[var(--color-text-secondary)]'}`} aria-hidden="true" />
              <span className={`text-xs font-semibold ${preference === 'auto' ? 'text-[var(--color-text-primary)]' : 'text-[var(--color-text-secondary)]'}`}>
                {t('settings.auto')}
              </span>
            </button>
          </div>

          {preference === 'auto' && (
            <p className="text-xs text-[var(--color-text-secondary)] text-center mt-2">
              {t('settings.currentTheme', { theme: systemTheme === 'dark' ? t('settings.systemDark') : t('settings.systemLight') })}
            </p>
          )}
        </div>
      </Card>
    </div>
  );
}
