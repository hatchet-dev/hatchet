import { toReservationQuote } from './reservation-options';
import type {
  ReservationOption,
  ReservationQuote,
  ReservationSelection,
} from './types';
import { getPlanChangeErrorMessage } from '@/hooks/use-subscription-upgrade';
import { queries } from '@/lib/api';
import { controlPlaneApi } from '@/lib/api/api';
import type { UpdateOrganizationReservationRequest } from '@/lib/api/generated/control-plane/data-contracts';
import { ReservationTerm as ApiReservationTerm } from '@/lib/api/generated/control-plane/data-contracts';
import queryClient from '@/query-client';
import { useMutation } from '@tanstack/react-query';
import { useCallback } from 'react';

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

interface UseReservedRunsOptions {
  organizationId: string;
  options: ReservationOption[];
  onUpdated: () => void;
}

export function useReservedRuns({
  organizationId,
  options,
  onUpdated,
}: UseReservedRunsOptions) {
  const request = (selection: ReservationSelection) =>
    reservationRequest(
      selection,
      options.find((o) => o.id === selection.optionId)?.reservedRuns ?? 0,
    );

  const previewMutation = useMutation({
    mutationKey: ['organization-reservation:preview', organizationId],
    mutationFn: async (selection: ReservationSelection) =>
      (
        await controlPlaneApi.organizationReservationPreview(
          organizationId,
          request(selection),
        )
      ).data,
  });

  const updateMutation = useMutation({
    mutationKey: ['organization-reservation:update', organizationId],
    mutationFn: async (selection: ReservationSelection) =>
      (
        await controlPlaneApi.organizationReservationUpdate(
          organizationId,
          request(selection),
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
      onUpdated();
    },
  });

  const { mutate: mutatePreview, reset: resetPreview } = previewMutation;
  const { mutate: mutateUpdate, reset: resetUpdate } = updateMutation;

  const reset = useCallback(() => {
    resetPreview();
    resetUpdate();
  }, [resetPreview, resetUpdate]);

  const review = useCallback(
    (selection: ReservationSelection) => {
      reset();
      mutatePreview(selection);
    },
    [reset, mutatePreview],
  );

  const update = useCallback(
    (selection: ReservationSelection) => mutateUpdate(selection),
    [mutateUpdate],
  );

  const quote: ReservationQuote | null = previewMutation.data
    ? toReservationQuote(previewMutation.data)
    : null;
  const errors = [previewMutation.error, updateMutation.error]
    .filter((error) => !!error)
    .map(errorMessage);

  return {
    review,
    update,
    reset,
    quote,
    errors,
    isSubmitting: updateMutation.isPending,
  };
}
