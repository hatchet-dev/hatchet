import { useSearchParams } from '@/lib/router-helpers';
import type { ColumnFiltersState, Updater } from '@tanstack/react-table';
import { useCallback, useMemo, useState } from 'react';
import type { z } from 'zod';

type FilterMapping<T> = {
  [K in keyof T]: string;
};

interface ZodColumnFilters<S> {
  state: S;
  setState: (newValue: S) => void;
  columnFilters: ColumnFiltersState;
  setColumnFilters: (updater: Updater<ColumnFiltersState>) => void;
  resetFilters: () => void;
}

export function useZodColumnFilters<S extends Record<string, unknown>>(
  schema: z.ZodType<S, z.ZodTypeDef, unknown>,
  key: string,
  filterMapping: FilterMapping<S>,
  { replaceHistoryEntryOnChange = false, keepChangesInMemory = false } = {},
): ZodColumnFilters<S> {
  const [searchParams, setSearchParams] = useSearchParams();

  const stateInSearchParams = useMemo((): S => {
    const rawValue = searchParams.get(key);

    if (!rawValue) {
      return schema.parse({});
    }

    try {
      return schema.parse(JSON.parse(rawValue));
    } catch {
      return schema.parse({});
    }
  }, [searchParams, key, schema]);

  // With keepChangesInMemory the search params are only read once, as the
  // starting value, and never written.
  const [stateInMemory, setStateInMemory] = useState(stateInSearchParams);
  const state = keepChangesInMemory ? stateInMemory : stateInSearchParams;

  const setQueryState = useCallback(
    (newValue: S) => {
      if (keepChangesInMemory) {
        setStateInMemory(newValue);
        return;
      }

      setSearchParams(
        (prev) => ({
          ...Object.fromEntries(prev.entries()),
          [key]: newValue,
        }),
        { replace: replaceHistoryEntryOnChange },
      );
    },
    [key, setSearchParams, replaceHistoryEntryOnChange, keepChangesInMemory],
  );

  const columnFilters = useMemo<ColumnFiltersState>(() => {
    const filters: ColumnFiltersState = [];

    Object.entries(filterMapping).forEach(([schemaKey, columnId]) => {
      const value = state[schemaKey];
      if (value !== undefined && value !== null) {
        if (Array.isArray(value) && value.length > 0) {
          filters.push({ id: columnId, value });
        } else if (typeof value === 'string' && value.length > 0) {
          filters.push({ id: columnId, value });
        } else if (typeof value === 'number' || typeof value === 'boolean') {
          filters.push({ id: columnId, value });
        }
      }
    });

    return filters;
  }, [state, filterMapping]);

  const setColumnFilters = useCallback(
    (updater: Updater<ColumnFiltersState>) => {
      const currentColumnFilters = columnFilters;
      const newColumnFilters =
        typeof updater === 'function' ? updater(currentColumnFilters) : updater;

      const newQueryState = Object.fromEntries(Object.entries(state));

      Object.keys(filterMapping).forEach((schemaKey) => {
        const currentValue = state[schemaKey];
        if (Array.isArray(currentValue)) {
          newQueryState[schemaKey] = [];
        } else {
          newQueryState[schemaKey] = undefined;
        }
      });

      newColumnFilters.forEach((filter) => {
        const schemaKey = Object.entries(filterMapping).find(
          ([, columnId]) => columnId === filter.id,
        )?.[0];

        if (schemaKey) {
          newQueryState[schemaKey] = filter.value;
        }
      });

      const parsed = schema.safeParse(newQueryState);
      setQueryState(parsed.success ? parsed.data : schema.parse({}));
    },
    [columnFilters, state, setQueryState, filterMapping, schema],
  );

  const resetFilters = useCallback(() => {
    const defaultState = schema.parse({});
    setQueryState(defaultState);
  }, [schema, setQueryState]);

  return {
    state,
    setState: setQueryState,
    columnFilters,
    setColumnFilters,
    resetFilters,
  };
}
