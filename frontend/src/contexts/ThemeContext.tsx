import { useMemo, type ReactNode } from 'react';
import { useTheme } from '../hooks/useTheme';
import { ThemeContext } from './ThemeContextCore';

export function ThemeProvider({ children }: { children: ReactNode }) {
  const { preference, effectiveTheme, systemTheme, setPreference } = useTheme();
  const value = useMemo(
    () => ({ preference, effectiveTheme, systemTheme, setPreference }),
    [preference, effectiveTheme, systemTheme, setPreference],
  );

  return (
    <ThemeContext.Provider value={value}>
      {children}
    </ThemeContext.Provider>
  );
}
