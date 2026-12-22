import { useMemo, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Theme } from '@astryxdesign/core/theme';
import { InternationalizationProvider } from '@astryxdesign/core/i18n';
import { LayerProvider } from '@astryxdesign/core/Layer';
import deDE from '@astryxdesign/core/locales/de-DE.generated.js';
import { neutralTheme } from '@astryxdesign/theme-neutral/built';
import { useTheme } from '../hooks/useTheme';
import { ThemeContext } from './ThemeContextCore';

const astryxMessages = {
  de: deDE,
  'de-DE': deDE,
};

export function ThemeProvider({ children }: { children: ReactNode }) {
  const { i18n } = useTranslation();
  const { preference, effectiveTheme, systemTheme, setPreference } = useTheme();
  const locale = i18n.resolvedLanguage?.startsWith('de') ? 'de-DE' : 'en';
  const value = useMemo(
    () => ({ preference, effectiveTheme, systemTheme, setPreference }),
    [preference, effectiveTheme, systemTheme, setPreference],
  );

  return (
    <InternationalizationProvider locale={locale} messages={astryxMessages}>
      <Theme theme={neutralTheme} mode={effectiveTheme}>
        <LayerProvider>
          <ThemeContext.Provider value={value}>
            {children}
          </ThemeContext.Provider>
        </LayerProvider>
      </Theme>
    </InternationalizationProvider>
  );
}
