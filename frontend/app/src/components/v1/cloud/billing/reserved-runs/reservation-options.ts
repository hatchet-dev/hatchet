import type {
  CurrentReservation,
  ReservationOption,
  ReservationQuote,
  ReservationTerm,
  UsagePeriod,
} from './types';
import type {
  OrganizationReservation,
  ReservationPlan,
  ReservationPreview,
  SubscriptionPlanFeatureOverage,
  UsageRates,
} from '@/lib/api/generated/control-plane/data-contracts';

export const PAYG_OPTION_ID = 'payg';

export function optionIdForRuns(reservedRuns: number): string {
  return reservedRuns === 0 ? PAYG_OPTION_ID : `reserved_${reservedRuns}`;
}

function centsPerMillion(overage?: SubscriptionPlanFeatureOverage): number {
  if (!overage) {
    return 0;
  }
  return Math.round(
    (overage.price / (overage.billingUnits || 1)) * 1_000_000 * 100,
  );
}

function overageCents(used: number, included: number, centsPerM: number) {
  return (Math.max(0, used - included) / 1_000_000) * centsPerM;
}

function monthlyBaseCents(plan: ReservationPlan): number {
  return plan.interval === 'year'
    ? Math.round(plan.amountCents / 12)
    : plan.amountCents;
}

export function buildReservationOptions(
  payAsYouGo: UsageRates,
  reservations: ReservationPlan[],
  usage: UsagePeriod,
): ReservationOption[] {
  const runRateCents = centsPerMillion(payAsYouGo.runOverage);
  const eventRateCents = centsPerMillion(payAsYouGo.eventOverage);
  const estimate = Math.round(
    overageCents(usage.runs, payAsYouGo.includedRuns, runRateCents) +
      overageCents(usage.events, payAsYouGo.includedEvents, eventRateCents),
  );
  const options: ReservationOption[] = [
    {
      id: PAYG_OPTION_ID,
      reservedRuns: 0,
      monthlyBaseCents: { annual: 0, prepaid_annual: 0 },
      runRateCents,
      eventRateCents,
      monthlyEstimateCents: { annual: estimate, prepaid_annual: estimate },
    },
  ];

  const sizes = [...new Set(reservations.map((r) => r.reservedRuns))].sort(
    (a, b) => a - b,
  );
  for (const reservedRuns of sizes) {
    const annual = reservations.find(
      (r) => r.reservedRuns === reservedRuns && r.term === 'annual',
    );
    const prepaid = reservations.find(
      (r) => r.reservedRuns === reservedRuns && r.term === 'prepaid_annual',
    );
    if (!annual || !prepaid) {
      continue;
    }

    const runRateCents = centsPerMillion(annual.runOverage);
    const eventRateCents = centsPerMillion(annual.eventOverage);
    const usageCents =
      overageCents(usage.runs, reservedRuns, runRateCents) +
      overageCents(usage.events, annual.includedEvents ?? 0, eventRateCents);
    const base = {
      annual: monthlyBaseCents(annual),
      prepaid_annual: monthlyBaseCents(prepaid),
    };

    options.push({
      id: optionIdForRuns(reservedRuns),
      reservedRuns,
      monthlyBaseCents: base,
      runRateCents,
      eventRateCents,
      monthlyEstimateCents: {
        annual: Math.round(base.annual + usageCents),
        prepaid_annual: Math.round(base.prepaid_annual + usageCents),
      },
    });
  }

  return options;
}

export function recommendedOptionId(
  options: ReservationOption[],
): string | undefined {
  let best: ReservationOption | undefined;
  for (const option of options) {
    if (
      !best ||
      option.monthlyEstimateCents.prepaid_annual <
        best.monthlyEstimateCents.prepaid_annual
    ) {
      best = option;
    }
  }
  return best?.id;
}

export function prepaidDiscountPercent(
  options: ReservationOption[],
): number | undefined {
  const reserved = options.find((o) => o.reservedRuns > 0);
  if (!reserved || reserved.monthlyBaseCents.annual === 0) {
    return undefined;
  }
  return Math.round(
    (1 -
      reserved.monthlyBaseCents.prepaid_annual /
        reserved.monthlyBaseCents.annual) *
      100,
  );
}

export function toCurrentReservation(
  reservation: OrganizationReservation | undefined,
  now: Date,
): CurrentReservation {
  if (!reservation) {
    return { optionId: PAYG_OPTION_ID, term: 'annual' };
  }
  const committed =
    !!reservation.committedUntil &&
    new Date(reservation.committedUntil).getTime() > now.getTime();
  return {
    optionId: optionIdForRuns(reservation.reservedRuns),
    term: reservation.term as ReservationTerm,
    lockedUntil: committed ? reservation.committedUntil : undefined,
  };
}

export function toReservationQuote(
  preview: ReservationPreview,
): ReservationQuote {
  return {
    dueTodayCents: preview.dueTodayCents,
    recurringCents: preview.recurringCents,
    recurringInterval: preview.recurringInterval,
    effectiveAt: preview.effectiveAt,
    commitmentEndsAt: preview.commitmentEndsAt,
  };
}

export function previousMonthWindow(now: Date) {
  const start = new Date(
    Date.UTC(now.getUTCFullYear(), now.getUTCMonth() - 1, 1),
  );
  const end = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), 1));
  return {
    start: start.toISOString(),
    end: end.toISOString(),
    label: start.toLocaleDateString('en-US', {
      month: 'long',
      timeZone: 'UTC',
    }),
  };
}
