import { useEffect, useLayoutEffect, useRef, useState } from 'react';

const LOCAL_STORAGE_EVENT = 'hatchet:local-storage';

type SetStateValue<T> = T | ((prev: T) => T);

export function useLocalStorageState<T>(
  key: string,
  defaultValue: T,
): [T, (value: SetStateValue<T>) => void] {
  const readStoredValue = (): T => {
    try {
      const item = window.localStorage.getItem(key);
      return item ? JSON.parse(item) : defaultValue;
    } catch {
      return defaultValue;
    }
  };

  const [state, setState] = useState<T>(readStoredValue);

  // The initializer runs once, so a caller whose key changes (for example
  // a tenant-scoped key after a tenant switch) must reload the new key's
  // value. Setting state during render makes React re-render before
  // committing, so no frame of the previous key's state is ever shown or
  // written under the new key.
  const [renderedKey, setRenderedKey] = useState(key);
  if (renderedKey !== key) {
    setRenderedKey(key);
    setState(readStoredValue());
  }

  // The latest value, so functional updates can be resolved outside React's
  // state updater: storage writes and the same-tab sync event are side
  // effects, and updaters may run during render (and twice in StrictMode).
  // Sync events update it too, so a functional update right after another
  // instance's (or tab's) change builds on that change before it commits.
  const latestRef = useRef(state);
  useLayoutEffect(() => {
    latestRef.current = state;
  });

  const setValue = (value: SetStateValue<T>) => {
    const next =
      typeof value === 'function'
        ? (value as (prev: T) => T)(latestRef.current)
        : value;
    latestRef.current = next;
    setState(next);

    try {
      window.localStorage.setItem(key, JSON.stringify(next));
    } catch (error) {
      console.warn(`Error setting localStorage key "${key}":`, error);
    }

    // Ensure other hook instances in the same tab update too (the native
    // `storage` event does not fire within the same document).
    window.dispatchEvent(
      new CustomEvent(LOCAL_STORAGE_EVENT, {
        detail: { key, value: next },
      }),
    );
  };

  useEffect(() => {
    const handleStorageChange = (e: StorageEvent) => {
      if (e.key === key && e.newValue) {
        try {
          const next = JSON.parse(e.newValue) as T;
          latestRef.current = next;
          setState(next);
        } catch (error) {
          console.warn(
            `Error parsing localStorage change for key "${key}":`,
            error,
          );
        }
      }
    };

    const handleInTabChange = (e: Event) => {
      const custom = e as CustomEvent<{ key?: string; value?: T }>;
      if (custom.detail?.key !== key) {
        return;
      }

      latestRef.current = custom.detail.value as T;
      setState(custom.detail.value as T);
    };

    window.addEventListener('storage', handleStorageChange);
    window.addEventListener(LOCAL_STORAGE_EVENT, handleInTabChange);
    return () => {
      window.removeEventListener('storage', handleStorageChange);
      window.removeEventListener(LOCAL_STORAGE_EVENT, handleInTabChange);
    };
  }, [key]);

  return [state, setValue];
}
