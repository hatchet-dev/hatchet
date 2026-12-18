import type {
  AddOn,
  ReservationOption,
  ReservationQuote,
  ReservationSelection,
  UsagePeriod,
} from './types';

const NOW = new Date('2026-12-16T10:00:00Z');

export const USAGE: UsagePeriod = {
  label: 'November',
  runs: 52_400_000,
  events: 3_100_000,
};

export const OPTIONS: ReservationOption[] = [
  {
    id: 'payg',
    reservedRuns: 0,
    monthlyBaseCents: { quarterly: 0, yearly: 0 },
    runRateCents: 3000,
    eventRateCents: 500,
    monthlyEstimateCents: { quarterly: 155_250, yearly: 155_250 },
  },
  {
    id: 'reserved_20m',
    reservedRuns: 20_000_000,
    monthlyBaseCents: { quarterly: 50_000, yearly: 45_000 },
    runRateCents: 2500,
    eventRateCents: 400,
    monthlyEstimateCents: { quarterly: 131_840, yearly: 126_840 },
  },
  {
    id: 'reserved_40m',
    reservedRuns: 40_000_000,
    monthlyBaseCents: { quarterly: 100_000, yearly: 90_000 },
    runRateCents: 2000,
    eventRateCents: 400,
    monthlyEstimateCents: { quarterly: 125_640, yearly: 115_640 },
  },
  {
    id: 'reserved_100m',
    reservedRuns: 100_000_000,
    monthlyBaseCents: { quarterly: 200_000, yearly: 180_000 },
    runRateCents: 1200,
    eventRateCents: 300,
    monthlyEstimateCents: { quarterly: 200_630, yearly: 180_630 },
  },
];

export { SALES_TIER } from './sales-tier';

export const RECOMMENDED_ID = 'reserved_40m';

export const SAVINGS_CENTS = 39_610;

export const COMPLIANCE_ADD_ON: AddOn = {
  id: 'compliance',
  name: 'Audit logs and HIPAA BAA',
  description:
    'Record who changed what across your organization, and sign a business associate agreement.',
  priceCents: 50_000,
  active: false,
};

function addMonths(date: Date, months: number): string {
  const next = new Date(date);
  next.setUTCMonth(next.getUTCMonth() + months);
  return next.toISOString();
}

export function quoteFor(
  selection: ReservationSelection,
  lockedUntil?: string,
): ReservationQuote {
  const option = OPTIONS.find((o) => o.id === selection.optionId) ?? OPTIONS[0];
  const base = option.monthlyBaseCents[selection.term];

  if (option.reservedRuns === 0) {
    return {
      dueTodayCents: 0,
      recurringCents: 0,
      recurringInterval: 'month',
      effectiveAt: lockedUntil ?? '2027-01-01T00:00:00Z',
    };
  }

  if (selection.term === 'yearly') {
    return {
      dueTodayCents: base * 12,
      recurringCents: base * 12,
      recurringInterval: 'year',
      commitmentEndsAt: addMonths(NOW, 12),
    };
  }

  return {
    dueTodayCents: base,
    recurringCents: base,
    recurringInterval: 'month',
    effectiveAt: NOW.toISOString(),
    commitmentEndsAt: addMonths(NOW, 3),
  };
}
