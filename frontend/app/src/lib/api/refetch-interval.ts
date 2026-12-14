export type LabeledRefetchInterval = {
  label: string;
  value: number | false;
};

export const REFETCH_INTERVAL_OPTIONS = [
  'off',
  '5s',
  '10s',
  '30s',
  '1m',
  '5m',
] as const;

export type RefetchIntervalOption = (typeof REFETCH_INTERVAL_OPTIONS)[number];

export const RefetchInterval = {
  off: {
    label: 'Off',
    value: false,
  },
  '5s': {
    label: '5s',
    value: 5000,
  },
  '10s': {
    label: '10s',
    value: 10_000,
  },
  '30s': {
    label: '30s',
    value: 30_000,
  },
  '1m': {
    label: '1m',
    value: 60_000,
  },
  '5m': {
    label: '5m',
    value: 300_000,
  },
} as const satisfies Record<RefetchIntervalOption, LabeledRefetchInterval>;
