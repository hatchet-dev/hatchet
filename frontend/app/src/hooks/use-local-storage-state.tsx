import { useEffect, useState } from 'react';
import { z } from 'zod';

const LOCAL_STORAGE_EVENT = 'hatchet:local-storage';

type SetStateValue<T> = T | ((prev: T) => T);

const inTabChangeSchema = z.object({ key: z.string(), value: z.unknown() });

function isUpdater<T>(value: SetStateValue<T>): value is (prev: T) => T {
  return typeof value === 'function';
}

function asStored<T>(value: unknown): T {
  // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- only this hook writes these keys and dispatches its event, with values of the caller's type
  return value as T;
}

function readStored<T>(raw: string): T {
  return asStored<T>(JSON.parse(raw));
}

export function useLocalStorageState<T>(
  key: string,
  defaultValue: T,
): [T, (value: SetStateValue<T>) => void] {
  const readStoredValue = (): T => {
    try {
      const item = window.localStorage.getItem(key);
      return item ? readStored<T>(item) : defaultValue;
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

  const setValue = (value: SetStateValue<T>) => {
    try {
      setState((prev) => {
        const next = isUpdater(value) ? value(prev) : value;
        window.localStorage.setItem(key, JSON.stringify(next));
        // Ensure other hook instances in the same tab update too (the native `storage`
        // event does not fire within the same document).
        window.dispatchEvent(
          new CustomEvent(LOCAL_STORAGE_EVENT, {
            detail: { key, value: next },
          }),
        );
        return next;
      });
    } catch (error) {
      console.warn(`Error setting localStorage key "${key}":`, error);
    }
  };

  useEffect(() => {
    const handleStorageChange = (e: StorageEvent) => {
      if (e.key === key && e.newValue) {
        try {
          setState(readStored<T>(e.newValue));
        } catch (error) {
          console.warn(
            `Error parsing localStorage change for key "${key}":`,
            error,
          );
        }
      }
    };

    const handleInTabChange = (e: Event) => {
      if (!(e instanceof CustomEvent)) {
        return;
      }
      const change = inTabChangeSchema.safeParse(e.detail);
      if (!change.success || change.data.key !== key) {
        return;
      }

      setState(asStored<T>(change.data.value));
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
