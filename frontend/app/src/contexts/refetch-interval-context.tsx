import { useLocalStorageState } from '@/hooks/use-local-storage-state';
import type {
  RefetchIntervalOption,
  LabeledRefetchInterval,
} from '@/lib/api/refetch-interval';
import {
  REFETCH_INTERVAL_OPTIONS,
  RefetchInterval,
} from '@/lib/api/refetch-interval';
import { useLocation } from '@tanstack/react-router';
import type { ReactNode } from 'react';
import {
  createContext,
  useCallback,
  useContext,
  useMemo,
  useEffect,
} from 'react';

interface RefetchIntervalContextType {
  isFrozen: boolean;
  setIsFrozen: (isFrozen: boolean) => void;
  userRefetchIntervalPreference: LabeledRefetchInterval;
  refetchInterval: number | false;
  setRefetchInterval: (interval: LabeledRefetchInterval) => void;
}

const RefetchIntervalContext = createContext<RefetchIntervalContextType | null>(
  null,
);

interface RefetchIntervalProviderProps {
  children: ReactNode;
}

const STORAGE_KEY = 'app-default-refetch-interval';

export const RefetchIntervalProvider = ({
  children,
}: RefetchIntervalProviderProps) => {
  const { pathname } = useLocation();
  const [storedInterval, setStoredInterval] =
    useLocalStorageState<RefetchIntervalOption>(STORAGE_KEY, '10s');
  const [isFrozen, setIsFrozen] = useLocalStorageState<boolean>(
    'app-refetch-interval-frozen',
    false,
  );

  const userRefetchIntervalPreference = useMemo(
    () => RefetchInterval[storedInterval],
    [storedInterval],
  );

  const refetchInterval = useMemo(() => {
    if (isFrozen) {
      return false;
    }

    return userRefetchIntervalPreference.value;
  }, [isFrozen, userRefetchIntervalPreference]);

  const setRefetchInterval = useCallback(
    (interval: LabeledRefetchInterval) => {
      const key = REFETCH_INTERVAL_OPTIONS.find(
        (option) => RefetchInterval[option].value === interval.value,
      );

      if (key) {
        setStoredInterval(key);
        setIsFrozen(false);
      }
    },
    [setStoredInterval, setIsFrozen],
  );

  const value = useMemo<RefetchIntervalContextType>(
    () => ({
      isFrozen,
      setIsFrozen,
      userRefetchIntervalPreference,
      refetchInterval,
      setRefetchInterval,
    }),
    [
      refetchInterval,
      setRefetchInterval,
      isFrozen,
      setIsFrozen,
      userRefetchIntervalPreference,
    ],
  );

  useEffect(() => {
    // unfreeze refetches on route change
    if (isFrozen) {
      setIsFrozen(false);
    }

    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [pathname]);

  return (
    <RefetchIntervalContext.Provider value={value}>
      {children}
    </RefetchIntervalContext.Provider>
  );
};

export const useRefetchInterval = () => {
  const context = useContext(RefetchIntervalContext);

  if (!context) {
    throw new Error(
      'useRefetchInterval must be used within a RefetchIntervalProvider',
    );
  }

  return context;
};
