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
  SubscriptionPlan,
  SubscriptionPlanFeature,
  SubscriptionPlanFeatureOverage,
} from '@/lib/api/generated/control-plane/data-contracts';

export const PAYG_OPTION_ID = 'payg';

const RUNS_FEATURE = 'task_runs';
const EVENTS_FEATURE = 'events';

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

function planFeature(
  plan: SubscriptionPlan | undefined,
  featureId: string,
): SubscriptionPlanFeature | undefined {
  return plan?.featureGroups
    ?.flatMap((group) => group.features)
    .find((feature) => feature.featureId === featureId);
}

function monthlyBaseCents(plan: ReservationPlan): number {
  return plan.interval === 'year'
    ? Math.round(plan.amountCents / 12)
    : plan.amountCents;
}

export function buildReservationOptions(
  payAsYouGo: SubscriptionPlan | undefined,
  reservations: ReservationPlan[],
  usage: UsagePeriod,
): ReservationOption[] {
  const options: ReservationOption[] = [];

  if (payAsYouGo) {
    const runs = planFeature(payAsYouGo, RUNS_FEATURE);
    const events = planFeature(payAsYouGo, EVENTS_FEATURE);
    const runRateCents = centsPerMillion(runs?.overage);
    const eventRateCents = centsPerMillion(events?.overage);
    const estimate = Math.round(
      overageCents(usage.runs, runs?.includedUsage ?? 0, runRateCents) +
        overageCents(usage.events, events?.includedUsage ?? 0, eventRateCents),
    );
    options.push({
      id: PAYG_OPTION_ID,
      reservedRuns: 0,
      monthlyBaseCents: { quarterly: 0, yearly: 0 },
      runRateCents,
      eventRateCents,
      monthlyEstimateCents: { quarterly: estimate, yearly: estimate },
    });
  }

  const sizes = [...new Set(reservations.map((r) => r.reservedRuns))].sort(
    (a, b) => a - b,
  );
  for (const reservedRuns of sizes) {
    const quarterly = reservations.find(
      (r) => r.reservedRuns === reservedRuns && r.term === 'quarterly',
    );
    const yearly = reservations.find(
      (r) => r.reservedRuns === reservedRuns && r.term === 'yearly',
    );
    if (!quarterly || !yearly) {
      continue;
    }

    const runRateCents = centsPerMillion(quarterly.runOverage);
    const eventRateCents = centsPerMillion(quarterly.eventOverage);
    const usageCents =
      overageCents(usage.runs, reservedRuns, runRateCents) +
      overageCents(usage.events, quarterly.includedEvents ?? 0, eventRateCents);
    const base = {
      quarterly: monthlyBaseCents(quarterly),
      yearly: monthlyBaseCents(yearly),
    };

    options.push({
      id: optionIdForRuns(reservedRuns),
      reservedRuns,
      monthlyBaseCents: base,
      runRateCents,
      eventRateCents,
      monthlyEstimateCents: {
        quarterly: Math.round(base.quarterly + usageCents),
        yearly: Math.round(base.yearly + usageCents),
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
      option.monthlyEstimateCents.yearly < best.monthlyEstimateCents.yearly
    ) {
      best = option;
    }
  }
  return best?.id;
}

export function yearlyDiscountPercent(
  options: ReservationOption[],
): number | undefined {
  const reserved = options.find((o) => o.reservedRuns > 0);
  if (!reserved || reserved.monthlyBaseCents.quarterly === 0) {
    return undefined;
  }
  return Math.round(
    (1 -
      reserved.monthlyBaseCents.yearly / reserved.monthlyBaseCents.quarterly) *
      100,
  );
}

export function toCurrentReservation(
  reservation: OrganizationReservation | undefined,
  now: Date,
): CurrentReservation {
  if (!reservation) {
    return { optionId: PAYG_OPTION_ID, term: 'quarterly' };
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
