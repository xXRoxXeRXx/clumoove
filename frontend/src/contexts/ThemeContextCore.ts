import { createContext } from 'react';
import type { ThemePreference, EffectiveTheme } from '../hooks/useTheme';

export interface ThemeContextValue {
  preference: ThemePreference;
  effectiveTheme: EffectiveTheme;
  systemTheme: EffectiveTheme;
  setPreference: (preference: ThemePreference) => void;
}

export const ThemeContext = createContext<ThemeContextValue | undefined>(undefined);
