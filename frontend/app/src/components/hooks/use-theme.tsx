import { isOneOf } from '@/lib/utils';
import {
  createContext,
  useContext,
  useEffect,
  useState,
  useSyncExternalStore,
} from 'react';

type DisplayableTheme = 'dark' | 'light';
const SELECTABLE_THEMES = ['dark', 'light', 'system'] as const;
type SelectableTheme = (typeof SELECTABLE_THEMES)[number];

type ThemeProviderProps = {
  children: React.ReactNode;
  defaultTheme?: SelectableTheme;
  storageKey?: string;
};

type ThemeProviderState = {
  theme: SelectableTheme;
  setTheme: (theme: SelectableTheme) => void;
  toggleTheme: () => void;
  currentlyVisibleTheme: DisplayableTheme;
};

const initialState: ThemeProviderState = {
  theme: 'system',
  setTheme: () => null,
  toggleTheme: () => null,
  currentlyVisibleTheme: 'light',
};

const ThemeProviderContext = createContext<ThemeProviderState>(initialState);

const darkSchemeQuery = '(prefers-color-scheme: dark)';

const subscribeToSystemTheme = (onChange: () => void) => {
  const mediaQuery = window.matchMedia(darkSchemeQuery);
  mediaQuery.addEventListener('change', onChange);
  return () => mediaQuery.removeEventListener('change', onChange);
};

const getSystemTheme = (): DisplayableTheme =>
  window.matchMedia(darkSchemeQuery).matches ? 'dark' : 'light';

export function ThemeProvider({
  children,
  defaultTheme = 'system',
  storageKey = 'vite-ui-theme',
  ...props
}: ThemeProviderProps) {
  const [theme, setTheme] = useState<SelectableTheme>(() => {
    const stored = localStorage.getItem(storageKey);
    return stored && isOneOf(SELECTABLE_THEMES, stored) ? stored : defaultTheme;
  });

  const systemTheme = useSyncExternalStore(
    subscribeToSystemTheme,
    getSystemTheme,
  );
  const currentlyVisibleTheme = theme === 'system' ? systemTheme : theme;

  useEffect(() => {
    const root = window.document.documentElement;
    root.classList.remove('light', 'dark');
    root.classList.add(currentlyVisibleTheme);
  }, [currentlyVisibleTheme]);

  const setThemeAndLocal = (theme: SelectableTheme) => {
    localStorage.setItem(storageKey, theme);
    setTheme(theme);
  };

  const toggleTheme = () => {
    setThemeAndLocal(theme === 'dark' ? 'light' : 'dark');
  };

  const value = {
    theme,
    setTheme: setThemeAndLocal,
    toggleTheme,
    currentlyVisibleTheme,
  };

  return (
    <ThemeProviderContext.Provider {...props} value={value}>
      {children}
    </ThemeProviderContext.Provider>
  );
}

export const useTheme = () => {
  const context = useContext(ThemeProviderContext);

  if (context === undefined) {
    throw new Error('useTheme must be used within a ThemeProvider');
  }

  return context;
};
