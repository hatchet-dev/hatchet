import { payAsYouGoPlan } from '../subscription-plan-code';
import { PayAsYouGoPlanCard } from './pay-as-you-go-plan-card';
import {
  buildReservationOptions,
  PAYG_OPTION_ID,
  previousMonthWindow,
  prepaidDiscountPercent,
  recommendedOptionId,
  toCurrentReservation,
  toReservationQuote,
} from './reservation-options';
import { ReserveRunsDialog } from './reserve-runs-dialog';
import { SALES_TIER } from './sales-tier';
import type { ReservationSelection, ReservationTerm } from './types';
import { getPlanChangeErrorMessage } from '@/hooks/use-subscription-upgrade';
import { queries } from '@/lib/api';
import { controlPlaneApi } from '@/lib/api/api';
import type {
  OrganizationReservation,
  SubscriptionPlan,
  UpdateOrganizationReservationRequest,
} from '@/lib/api/generated/control-plane/data-contracts';
import { ReservationTerm as ApiReservationTerm } from '@/lib/api/generated/control-plane/data-contracts';
import queryClient from '@/query-client';
import { useMutation, useQuery } from '@tanstack/react-query';
import { useMemo, useState } from 'react';

export interface ReservedRunsPlanProps {
  organizationId: string;
  plans?: SubscriptionPlan[];
  reservation?: OrganizationReservation;
  periodToDateCents?: number;
  currency?: string;
  nextChargeAt?: string;
  endsAt?: string;
  contactSalesUrl: string;
  onManageBilling: () => void;
  onViewBreakdown: () => void;
}

function reservationRequest(
  selection: ReservationSelection,
  reservedRuns: number,
): UpdateOrganizationReservationRequest {
  if (reservedRuns === 0) {
    return { reservedRuns: 0 };
  }
  return {
    reservedRuns,
    term:
      selection.term === 'prepaid_annual'
        ? ApiReservationTerm.PrepaidAnnual
        : ApiReservationTerm.Annual,
  };
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return !!value && typeof value === 'object';
}

function errorMessage(error: unknown): string {
  const response = isRecord(error) ? error.response : undefined;
  const data = isRecord(response) ? response.data : undefined;
  const errors = isRecord(data) ? data.errors : undefined;
  const first: unknown = Array.isArray(errors) ? errors[0] : undefined;
  if (isRecord(first) && typeof first.description === 'string') {
    return first.description;
  }
  return getPlanChangeErrorMessage(error);
}

export function ReservedRunsPlan({
  organizationId,
  plans,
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

  const reservationPlans = useQuery({
    ...queries.controlPlane.subscriptionPlans(),
    select: (data) => data.reservations ?? [],
  });
  const usageQuery = useQuery({
    ...queries.controlPlane.usageTimeseries(organizationId, {
      start: usageWindow.start,
      end: usageWindow.end,
    }),
    enabled: (reservationPlans.data?.length ?? 0) > 0,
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
      buildReservationOptions(
        payAsYouGoPlan(plans),
        reservationPlans.data ?? [],
        usage,
      ),
    [plans, reservationPlans.data, usage],
  );

  const canReserve = options.some((o) => o.reservedRuns > 0);

  const current = useMemo(
    () => toCurrentReservation(reservation, now),
    [reservation, now],
  );

  const runsFor = (selection: ReservationSelection) =>
    options.find((o) => o.id === selection.optionId)?.reservedRuns ?? 0;

  const preview = useMutation({
    mutationKey: ['organization-reservation:preview', organizationId],
    mutationFn: async (selection: ReservationSelection) =>
      (
        await controlPlaneApi.organizationReservationPreview(
          organizationId,
          reservationRequest(selection, runsFor(selection)),
        )
      ).data,
  });

  const update = useMutation({
    mutationKey: ['organization-reservation:update', organizationId],
    mutationFn: async (selection: ReservationSelection) =>
      (
        await controlPlaneApi.organizationReservationUpdate(
          organizationId,
          reservationRequest(selection, runsFor(selection)),
        )
      ).data,
    onSuccess: async (data) => {
      if (data.checkoutUrl) {
        window.location.href = data.checkoutUrl;
        return;
      }
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: queries.controlPlane.billing(organizationId).queryKey,
        }),
        queryClient.invalidateQueries({
          queryKey: queries.controlPlane.invoices(organizationId).queryKey,
        }),
      ]);
      setOpen(false);
    },
  });

  const errors = [preview.error, update.error]
    .filter((error) => !!error)
    .map(errorMessage);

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
                preview.reset();
                update.reset();
                setOpen(true);
              }
            : undefined
        }
        reserveLoading={usageQuery.isLoading}
        onManageBilling={onManageBilling}
        onViewBreakdown={onViewBreakdown}
      />
      {open && canReserve ? (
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
          salesTier={SALES_TIER}
          quote={preview.data ? toReservationQuote(preview.data) : null}
          isSubmitting={update.isPending}
          errors={errors}
          onReview={(selection) => {
            update.reset();
            preview.reset();
            preview.mutate(selection);
          }}
          onConfirm={(selection) => update.mutate(selection)}
          onContactSales={() =>
            window.open(contactSalesUrl, '_blank', 'noreferrer')
          }
        />
      ) : null}
    </>
  );
}
