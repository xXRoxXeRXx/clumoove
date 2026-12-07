import { useTranslation } from 'react-i18next';
import {
  ComputerDesktopIcon as Monitor,
  MoonIcon as Moon,
  SunIcon as Sun,
  SwatchIcon as Palette,
} from '../icons';
import { useThemeContext } from '../../contexts/useThemeContext';
import { cardCls, sectionTitleCls } from './shared';

export function AppearanceTab() {
  const { t } = useTranslation();
  const { preference, setPreference, systemTheme } = useThemeContext();

  return (
    <div className="grid md:grid-cols-2 gap-6">
      <div className={cardCls}>
        <div className="flex items-center gap-2 pb-3 border-b border-[var(--color-border-light)]">
          <Palette className="w-4 h-4 text-[var(--color-text-muted)]" aria-hidden="true" />
          <h3 className={sectionTitleCls}>{t('settings.appearance')}</h3>
        </div>

        <p className="text-[10px] text-[var(--color-text-muted)] font-sans leading-relaxed">
          {t('settings.appearanceHint')}
        </p>

        <div className="grid grid-cols-3 gap-3" role="group" aria-label={t('settings.appearance')}>
          <button
            type="button"
            onClick={() => setPreference('light')}
            aria-pressed={preference === 'light'}
            className={`flex flex-col items-center gap-2 p-4 rounded-xl border-2 transition-all cursor-pointer ${
              preference === 'light'
                ? 'border-[var(--color-text-primary)] bg-[var(--color-bg-tertiary)]'
                : 'border-[var(--color-border)] bg-[var(--color-bg-secondary)]/50 hover:border-[var(--color-border)] hover:bg-[var(--color-bg-tertiary)]'
            }`}
          >
            <Sun className={`w-6 h-6 ${preference === 'light' ? 'text-[var(--color-text-primary)]' : 'text-[var(--color-text-muted)]'}`} aria-hidden="true" />
            <span className={`text-xs font-bold font-mono ${preference === 'light' ? 'text-[var(--color-text-primary)]' : 'text-[var(--color-text-secondary)]'}`}>
              {t('settings.light')}
            </span>
          </button>

          <button
            type="button"
            onClick={() => setPreference('dark')}
            aria-pressed={preference === 'dark'}
            className={`flex flex-col items-center gap-2 p-4 rounded-xl border-2 transition-all cursor-pointer ${
              preference === 'dark'
                ? 'border-[var(--color-text-primary)] bg-[var(--color-bg-tertiary)]'
                : 'border-[var(--color-border)] bg-[var(--color-bg-secondary)]/50 hover:border-[var(--color-border)] hover:bg-[var(--color-bg-tertiary)]'
            }`}
          >
            <Moon className={`w-6 h-6 ${preference === 'dark' ? 'text-[var(--color-text-primary)]' : 'text-[var(--color-text-muted)]'}`} aria-hidden="true" />
            <span className={`text-xs font-bold font-mono ${preference === 'dark' ? 'text-[var(--color-text-primary)]' : 'text-[var(--color-text-secondary)]'}`}>
              {t('settings.dark')}
            </span>
          </button>

          <button
            type="button"
            onClick={() => setPreference('auto')}
            aria-pressed={preference === 'auto'}
            className={`flex flex-col items-center gap-2 p-4 rounded-xl border-2 transition-all cursor-pointer ${
              preference === 'auto'
                ? 'border-[var(--color-text-primary)] bg-[var(--color-bg-tertiary)]'
                : 'border-[var(--color-border)] bg-[var(--color-bg-secondary)]/50 hover:border-[var(--color-border)] hover:bg-[var(--color-bg-tertiary)]'
            }`}
          >
            <Monitor className={`w-6 h-6 ${preference === 'auto' ? 'text-[var(--color-text-primary)]' : 'text-[var(--color-text-muted)]'}`} aria-hidden="true" />
            <span className={`text-xs font-bold font-mono ${preference === 'auto' ? 'text-[var(--color-text-primary)]' : 'text-[var(--color-text-secondary)]'}`}>
              {t('settings.auto')}
            </span>
          </button>
        </div>

        {preference === 'auto' && (
          <p className="text-[10px] text-[var(--color-text-muted)] font-mono text-center mt-2">
            {t('settings.currentTheme', { theme: systemTheme === 'dark' ? t('settings.systemDark') : t('settings.systemLight') })}
          </p>
        )}
      </div>
    </div>
  );
}
