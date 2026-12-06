import { useLocalStorageState } from './use-local-storage-state';

export type TimestampFormat = 'relative' | 'absolute';

const TIMESTAMP_FORMAT_KEY = 'hatchet:data-table-timestamp-format';

export function useTimestampFormat() {
  return useLocalStorageState<TimestampFormat>(
    TIMESTAMP_FORMAT_KEY,
    'relative',
  );
}
