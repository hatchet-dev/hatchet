import {
  ReservationInterval,
  ReservationTerm,
} from '../../../../../lib/api/generated/control-plane/data-contracts';
import type {
  ReservationPlan,
  SubscriptionPlan,
} from '../../../../../lib/api/generated/control-plane/data-contracts';
import {
  buildReservationOptions,
  previousMonthWindow,
  prepaidDiscountPercent,
  recommendedOptionId,
  toCurrentReservation,
} from './reservation-options';
import assert from 'node:assert/strict';
import test from 'node:test';

const usageBased = (price: number) => ({
  price,
  billingUnits: 1,
  usageModel: 'usage_based',
});

const payAsYouGo: SubscriptionPlan = {
  planCode: 'pay-as-you-go',
  name: 'Pay As You Go',
  description: '',
  amountCents: 0,
  featureGroups: [
    {
      name: 'Usage',
      features: [
        {
          featureId: 'task_runs',
          name: 'Task Runs',
          featureType: 'metered',
          included: true,
          includedUsage: 1_000_000,
          unlimited: false,
          overage: usageBased(0.00003),
        },
        {
          featureId: 'events',
          name: 'External Events',
          featureType: 'metered',
          included: true,
          includedUsage: 1_000_000,
          unlimited: false,
          overage: usageBased(0.000005),
        },
      ],
    },
  ],
} as SubscriptionPlan;

function reservation(
  reservedRuns: number,
  term: ReservationTerm,
  amountCents: number,
  runPrice: number,
): ReservationPlan {
  return {
    planCode: `plan_${reservedRuns}_${term}`,
    reservedRuns,
    term,
    amountCents,
    interval:
      term === ReservationTerm.PrepaidAnnual
        ? ReservationInterval.Year
        : ReservationInterval.Month,
    runOverage: usageBased(runPrice),
    eventOverage: usageBased(0.000004),
    includedEvents: 1_000_000,
  };
}

const reservations = [
  reservation(40_000_000, ReservationTerm.Annual, 100_000, 0.00002),
  reservation(40_000_000, ReservationTerm.PrepaidAnnual, 1_020_000, 0.00002),
  reservation(20_000_000, ReservationTerm.Annual, 50_000, 0.000025),
  reservation(20_000_000, ReservationTerm.PrepaidAnnual, 510_000, 0.000025),
];

const usage = { label: 'November', runs: 52_400_000, events: 3_100_000 };

test('builds pay as you go and reservation options from plan prices', () => {
  const options = buildReservationOptions(payAsYouGo, reservations, usage);

  assert.deepEqual(
    options.map((o) => o.id),
    ['payg', 'reserved_20000000', 'reserved_40000000'],
  );
  assert.deepEqual(options[0].monthlyEstimateCents, {
    annual: 155_250,
    prepaid_annual: 155_250,
  });
  assert.deepEqual(options[1].monthlyBaseCents, {
    annual: 50_000,
    prepaid_annual: 42_500,
  });
  assert.equal(options[1].runRateCents, 2500);
  assert.equal(options[1].eventRateCents, 400);
  assert.deepEqual(options[2].monthlyEstimateCents, {
    annual: 125_640,
    prepaid_annual: 110_640,
  });
  assert.equal(recommendedOptionId(options), 'reserved_40000000');
  assert.equal(prepaidDiscountPercent(options), 15);
});

test('skips a size missing one of its terms', () => {
  const options = buildReservationOptions(
    payAsYouGo,
    reservations.slice(0, 3),
    usage,
  );
  assert.deepEqual(
    options.map((o) => o.id),
    ['payg', 'reserved_40000000'],
  );
});

test('only locks a reservation whose commitment has not ended', () => {
  const now = new Date('2027-02-01T00:00:00Z');

  assert.deepEqual(toCurrentReservation(undefined, now), {
    optionId: 'payg',
    term: 'annual',
  });
  assert.equal(
    toCurrentReservation(
      {
        reservedRuns: 20_000_000,
        term: ReservationTerm.Annual,
        committedUntil: '2027-03-18T10:16:56Z',
      },
      now,
    ).lockedUntil,
    '2027-03-18T10:16:56Z',
  );
  assert.equal(
    toCurrentReservation(
      {
        reservedRuns: 20_000_000,
        term: ReservationTerm.Annual,
        committedUntil: '2027-01-18T10:16:56Z',
      },
      now,
    ).lockedUntil,
    undefined,
  );
});

test('uses the previous calendar month as the usage window', () => {
  assert.deepEqual(previousMonthWindow(new Date('2027-01-05T12:00:00Z')), {
    start: '2026-12-01T00:00:00.000Z',
    end: '2027-01-01T00:00:00.000Z',
    label: 'December',
  });
});
