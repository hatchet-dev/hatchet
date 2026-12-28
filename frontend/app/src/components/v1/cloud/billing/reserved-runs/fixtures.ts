import type {
  AddOn,
  CurrentReservation,
  ReservationOption,
  ReservationQuote,
  ReservationSelection,
  UsagePeriod,
} from './types';
import type { ReservationSalesTier } from '@/lib/api/generated/control-plane/data-contracts';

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
    monthlyBaseCents: { annual: 0, prepaid_annual: 0 },
    runRateCents: 3000,
    eventRateCents: 500,
    monthlyEstimateCents: { annual: 155_250, prepaid_annual: 155_250 },
  },
  {
    id: 'reserved_20m',
    reservedRuns: 20_000_000,
    monthlyBaseCents: { annual: 50_000, prepaid_annual: 42_500 },
    runRateCents: 2500,
    eventRateCents: 400,
    monthlyEstimateCents: { annual: 131_840, prepaid_annual: 124_340 },
  },
  {
    id: 'reserved_40m',
    reservedRuns: 40_000_000,
    monthlyBaseCents: { annual: 100_000, prepaid_annual: 85_000 },
    runRateCents: 2000,
    eventRateCents: 400,
    monthlyEstimateCents: { annual: 125_640, prepaid_annual: 110_640 },
  },
  {
    id: 'reserved_100m',
    reservedRuns: 100_000_000,
    monthlyBaseCents: { annual: 200_000, prepaid_annual: 170_000 },
    runRateCents: 1200,
    eventRateCents: 300,
    monthlyEstimateCents: { annual: 200_630, prepaid_annual: 170_630 },
  },
];

export const SALES_TIER: ReservationSalesTier = {
  reservedRuns: 400_000_000,
  fromMonthlyCents: 500_000,
};

export const RECOMMENDED_ID = 'reserved_40m';

export const SAVINGS_CENTS = 39_610;

export const COMPLIANCE_ADD_ON: AddOn = {
  id: 'compliance',
  name: 'Audit logs and HIPAA BAA',
  description:
    'Record who changed what across your organization, and sign a business associate agreement.',
  priceCents: 50_000,
  isActive: false,
};

function addMonths(date: Date, months: number): string {
  const next = new Date(date);
  next.setUTCMonth(next.getUTCMonth() + months);
  return next.toISOString();
}

export function quoteFor(
  selection: ReservationSelection,
  current?: CurrentReservation,
): ReservationQuote {
  const option = OPTIONS.find((o) => o.id === selection.optionId) ?? OPTIONS[0];
  const base = option.monthlyBaseCents[selection.term];
  const currentRuns =
    OPTIONS.find((o) => o.id === current?.optionId)?.reservedRuns ?? 0;
  const termEnd =
    current?.lockedUntil && option.reservedRuns < currentRuns
      ? current.lockedUntil
      : undefined;

  if (option.reservedRuns === 0) {
    return {
      dueTodayCents: 0,
      recurringCents: 0,
      recurringInterval: 'month',
      effectiveAt: termEnd ?? NOW.toISOString(),
    };
  }

  if (termEnd) {
    const prepaid = selection.term === 'prepaid_annual';
    return {
      dueTodayCents: 0,
      recurringCents: prepaid ? base * 12 : base,
      recurringInterval: prepaid ? 'year' : 'month',
      effectiveAt: termEnd,
      commitmentEndsAt: addMonths(new Date(termEnd), 12),
    };
  }

  if (selection.term === 'prepaid_annual') {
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
    commitmentEndsAt: addMonths(NOW, 12),
  };
}
