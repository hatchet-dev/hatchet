import { PayAsYouGoPlanCard } from './pay-as-you-go-plan-card';
import {
  buildReservationOptions,
  PAYG_OPTION_ID,
  previousMonthWindow,
  prepaidDiscountPercent,
  recommendedOptionId,
  toCurrentReservation,
} from './reservation-options';
import { ReserveRunsDialog } from './reserve-runs-dialog';
import type { ReservationTerm } from './types';
import { useReservedRuns } from './use-reserved-runs';
import { queries } from '@/lib/api';
import type { OrganizationReservation } from '@/lib/api/generated/control-plane/data-contracts';
import { useQuery } from '@tanstack/react-query';
import { useMemo, useState } from 'react';

export interface ReservedRunsPlanProps {
  organizationId: string;
  reservation?: OrganizationReservation;
  periodToDateCents?: number;
  currency?: string;
  nextChargeAt?: string;
  endsAt?: string;
  contactSalesUrl: string;
  onManageBilling: () => void;
  onViewBreakdown: () => void;
}

export function ReservedRunsPlan({
  organizationId,
  reservation,
  periodToDateCents,
  currency,
  nextChargeAt,
  endsAt,
  contactSalesUrl,
  onManageBilling,
  onViewBreakdown,
}: ReservedRunsPlanProps) {
  const [open, setOpen] = useState(false);
  const [now] = useState(() => new Date());
  const usageWindow = useMemo(() => previousMonthWindow(now), [now]);

  const offer = useQuery({
    ...queries.controlPlane.subscriptionPlans(),
    select: (data) =>
      data.reservations?.length &&
      data.payAsYouGoRates &&
      data.reservationSalesTier
        ? {
            reservations: data.reservations,
            payAsYouGoRates: data.payAsYouGoRates,
            salesTier: data.reservationSalesTier,
          }
        : undefined,
  });
  const usageQuery = useQuery({
    ...queries.controlPlane.usageTimeseries(organizationId, {
      start: usageWindow.start,
      end: usageWindow.end,
    }),
    enabled: !!offer.data,
  });

  const usage = useMemo(() => {
    const series = usageQuery.data?.series ?? [];
    return {
      label: usageWindow.label,
      runs: series.reduce((sum, point) => sum + point.taskRuns, 0),
      events: series.reduce((sum, point) => sum + point.events, 0),
    };
  }, [usageQuery.data, usageWindow.label]);

  const options = useMemo(
    () =>
      offer.data
        ? buildReservationOptions(
            offer.data.payAsYouGoRates,
            offer.data.reservations,
            usage,
          )
        : [],
    [offer.data, usage],
  );

  const canReserve = options.some((o) => o.reservedRuns > 0);

  const current = useMemo(
    () => toCurrentReservation(reservation, now),
    [reservation, now],
  );

  const reservedRuns = useReservedRuns({
    organizationId,
    options,
    onUpdated: () => setOpen(false),
  });

  const reservedOption =
    current.optionId === PAYG_OPTION_ID
      ? undefined
      : options.find((o) => o.id === current.optionId);

  return (
    <>
      <PayAsYouGoPlanCard
        periodToDateCents={periodToDateCents}
        currency={currency}
        nextChargeAt={nextChargeAt}
        endsAt={endsAt}
        reservation={
          reservation
            ? {
                reservedRuns: reservation.reservedRuns,
                monthlyBaseCents:
                  reservedOption?.monthlyBaseCents[
                    reservation.term as ReservationTerm
                  ],
                term: reservation.term as ReservationTerm,
                lockedUntil: current.lockedUntil,
              }
            : undefined
        }
        onReserve={
          canReserve
            ? () => {
                reservedRuns.reset();
                setOpen(true);
              }
            : undefined
        }
        reserveLoading={usageQuery.isLoading}
        onManageBilling={onManageBilling}
        onViewBreakdown={onViewBreakdown}
      />
      {open && canReserve && offer.data ? (
        <ReserveRunsDialog
          open={open}
          onOpenChange={setOpen}
          options={options}
          current={current}
          recommendedOptionId={
            reservation ? undefined : recommendedOptionId(options)
          }
          prepaidDiscountPercent={prepaidDiscountPercent(options)}
          usage={usage}
          usageUnavailable={usageQuery.isError}
          salesTier={offer.data.salesTier}
          quote={reservedRuns.quote}
          isSubmitting={reservedRuns.isSubmitting}
          errors={reservedRuns.errors}
          onReview={reservedRuns.review}
          onConfirm={reservedRuns.update}
          onContactSales={() =>
            window.open(contactSalesUrl, '_blank', 'noreferrer')
          }
        />
      ) : null}
    </>
  );
}
