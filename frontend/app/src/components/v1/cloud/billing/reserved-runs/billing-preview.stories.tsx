import { AddOnsCard } from './add-ons-card';
import {
  COMPLIANCE_ADD_ON,
  OPTIONS,
  RECOMMENDED_ID,
  SALES_TIER,
  SAVINGS_CENTS,
  USAGE,
  quoteFor,
} from './fixtures';
import type { PlanReservation } from './pay-as-you-go-plan-card';
import { PayAsYouGoPlanCard } from './pay-as-you-go-plan-card';
import { prepaidDiscountPercent } from './reservation-options';
import { ReservationSavingsAlert } from './reservation-savings-alert';
import { ReserveRunsDialog } from './reserve-runs-dialog';
import type { CurrentReservation, ReservationQuote } from './types';
import { Separator } from '@/components/v1/ui/separator';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { useState } from 'react';

interface BillingPreviewProps {
  reservation?: CurrentReservation;
  addOnActive: boolean;
  showSavings: boolean;
}

function BillingPreview({
  reservation: initialReservation,
  addOnActive: initialAddOnActive,
  showSavings: initialShowSavings,
}: BillingPreviewProps) {
  const [reservation, setReservation] = useState(initialReservation);
  const [addOnActive, setAddOnActive] = useState(initialAddOnActive);
  const [showSavings, setShowSavings] = useState(initialShowSavings);
  const [open, setOpen] = useState(false);
  const [quote, setQuote] = useState<ReservationQuote | null>(null);

  const option = OPTIONS.find((o) => o.id === reservation?.optionId);
  const planReservation: PlanReservation | undefined =
    reservation && option && option.reservedRuns > 0
      ? {
          reservedRuns: option.reservedRuns,
          monthlyBaseCents: option.monthlyBaseCents[reservation.term],
          term: reservation.term,
          lockedUntil: reservation.lockedUntil,
        }
      : undefined;

  return (
    <div className="max-w-4xl">
      <h3 className="text-xl font-semibold leading-tight text-foreground">
        Subscription
      </h3>
      <Separator className="my-4" />

      <div className="space-y-6">
        {showSavings && !planReservation ? (
          <ReservationSavingsAlert
            reservedRuns={40_000_000}
            savingsCents={SAVINGS_CENTS}
            periodLabel={USAGE.label}
            onReview={() => setOpen(true)}
            onDismiss={() => setShowSavings(false)}
          />
        ) : null}

        <PayAsYouGoPlanCard
          periodToDateCents={planReservation ? 104_280 : 81_315}
          nextChargeAt="2027-01-01T00:00:00Z"
          reservation={planReservation}
          onReserve={() => setOpen(true)}
          onManageBilling={() => undefined}
          onViewBreakdown={() => undefined}
        />

        <AddOnsCard
          addOns={[{ ...COMPLIANCE_ADD_ON, isActive: addOnActive }]}
          onAdd={() => setAddOnActive(true)}
          onRemove={() => setAddOnActive(false)}
        />
      </div>

      <ReserveRunsDialog
        open={open}
        onOpenChange={setOpen}
        options={OPTIONS}
        current={planReservation ? reservation : undefined}
        recommendedOptionId={planReservation ? undefined : RECOMMENDED_ID}
        usage={USAGE}
        salesTier={SALES_TIER}
        prepaidDiscountPercent={prepaidDiscountPercent(OPTIONS)}
        quote={quote}
        onReview={(selection) => {
          setQuote(null);
          setTimeout(
            () =>
              setQuote(
                quoteFor(selection, planReservation ? reservation : undefined),
              ),
            300,
          );
        }}
        onConfirm={(selection) => {
          const next = quoteFor(
            selection,
            planReservation ? reservation : undefined,
          );
          if (
            !next.effectiveAt ||
            next.effectiveAt !== reservation?.lockedUntil
          ) {
            setReservation({
              ...selection,
              lockedUntil: next.commitmentEndsAt,
            });
          }
          setOpen(false);
        }}
        onContactSales={() => undefined}
      />
    </div>
  );
}

const meta = {
  title: 'Billing/Reserved runs/Billing page',
  component: BillingPreview,
  tags: ['!test'],
  parameters: { layout: 'padded' },
} satisfies Meta<typeof BillingPreview>;

export default meta;
type Story = StoryObj<typeof meta>;

export const WouldSaveByReserving: Story = {
  args: { addOnActive: false, showSavings: true },
};

export const Reserved: Story = {
  args: {
    reservation: {
      optionId: 'reserved_40m',
      term: 'annual',
      lockedUntil: '2027-02-02T00:00:00Z',
    },
    addOnActive: true,
    showSavings: false,
  },
};

export const ReservedPrepaidAnnual: Story = {
  args: {
    reservation: {
      optionId: 'reserved_100m',
      term: 'prepaid_annual',
      lockedUntil: '2027-09-01T00:00:00Z',
    },
    addOnActive: false,
    showSavings: false,
  },
};
