import {
  formatDay,
  formatDollars,
  formatRuns,
  formatTerm,
  formatWholeDollars,
} from './format';
import { PAYG_OPTION_ID } from './reservation-options';
import type {
  CurrentReservation,
  ReservationOption,
  ReservationQuote,
  ReservationSelection,
  ReservationTerm,
  UsagePeriod,
} from './types';
import {
  SetupCard,
  setupCardDialogClassName,
} from '@/components/layout/setup-card';
import { Badge } from '@/components/v1/ui/badge';
import { Button } from '@/components/v1/ui/button';
import { Checkbox } from '@/components/v1/ui/checkbox';
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogTitle,
} from '@/components/v1/ui/dialog';
import { InlineError } from '@/components/v1/ui/inline-error';
import { Label } from '@/components/v1/ui/label';
import { Spinner } from '@/components/v1/ui/loading';
import { SegmentedControl } from '@/components/v1/ui/segmented-control';
import { Skeleton } from '@/components/v1/ui/skeleton';
import { RadioGroup, RadioGroupItem } from '@radix-ui/react-radio-group';
import { useState } from 'react';

function termOptions(
  prepaidDiscountPercent?: number,
): { value: ReservationTerm; label: string }[] {
  return [
    {
      value: 'prepaid_annual',
      label: prepaidDiscountPercent
        ? `Pre-paid Annual -${prepaidDiscountPercent}%`
        : 'Pre-paid Annual',
    },
    { value: 'annual', label: 'Annual' },
  ];
}

export interface ReserveRunsDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  options: ReservationOption[];
  current?: CurrentReservation;
  recommendedOptionId?: string;
  prepaidDiscountPercent?: number;
  usage: UsagePeriod;
  usageUnavailable?: boolean;
  salesTier: { reservedRuns: number; fromMonthlyCents: number };
  quote?: ReservationQuote | null;
  isSubmitting?: boolean;
  errors?: string[];
  onReview: (selection: ReservationSelection) => void;
  onConfirm: (selection: ReservationSelection) => void;
  onContactSales: () => void;
}

export function ReserveRunsDialog({
  open,
  onOpenChange,
  ...props
}: ReserveRunsDialogProps) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        className={`${setupCardDialogClassName} max-h-[90vh] max-w-2xl overflow-y-auto`}
      >
        <ReserveRunsFlow {...props} onCancel={() => onOpenChange(false)} />
      </DialogContent>
    </Dialog>
  );
}

function ReserveRunsFlow({
  options,
  current,
  recommendedOptionId,
  prepaidDiscountPercent,
  usage,
  usageUnavailable = false,
  salesTier,
  quote,
  isSubmitting = false,
  errors = [],
  onReview,
  onConfirm,
  onContactSales,
  onCancel,
}: Omit<ReserveRunsDialogProps, 'open' | 'onOpenChange'> & {
  onCancel: () => void;
}) {
  const [optionId, setOptionId] = useState(
    (current?.optionId === PAYG_OPTION_ID ? undefined : current?.optionId) ??
      recommendedOptionId ??
      current?.optionId ??
      options[0]?.id,
  );
  const [term, setTerm] = useState<ReservationTerm>(
    current && current.optionId !== PAYG_OPTION_ID
      ? current.term
      : 'prepaid_annual',
  );
  const [step, setStep] = useState<'pick' | 'confirm'>('pick');
  const [accepted, setAccepted] = useState(false);

  const currentOption = options.find((o) => o.id === current?.optionId);
  const paygEstimateCents = options.find((o) => o.reservedRuns === 0)
    ?.monthlyEstimateCents.annual;
  const locked = !!current?.lockedUntil;
  const selected = options.find((o) => o.id === optionId);
  const prepaidLocked = locked && current?.term === 'prepaid_annual';
  const selectedTerm: ReservationTerm =
    selected?.reservedRuns === 0 ? 'annual' : term;
  const unchanged =
    !!current && current.optionId === optionId && current.term === selectedTerm;
  const selection = { optionId, term: selectedTerm };

  if (step === 'confirm' && selected) {
    return (
      <ConfirmStep
        option={selected}
        term={selectedTerm}
        quote={quote}
        accepted={accepted}
        onAcceptedChange={setAccepted}
        isSubmitting={isSubmitting}
        errors={errors}
        onBack={() => {
          setAccepted(false);
          setStep('pick');
        }}
        onConfirm={() => onConfirm(selection)}
      />
    );
  }

  return (
    <>
      <DialogTitle className="sr-only">Reserve runs</DialogTitle>
      <SetupCard
        className="max-w-none"
        title="Reserve runs"
        description={
          <DialogDescription>
            Commit to a monthly volume for a lower rate.
            {usageUnavailable ? null : (
              <>
                {' '}
                Estimates use your {usage.label} usage: {formatRuns(usage.runs)}{' '}
                runs and {formatRuns(usage.events)} events.
              </>
            )}
          </DialogDescription>
        }
        footer={
          <>
            <Button variant="outline" onClick={onCancel}>
              Cancel
            </Button>
            <Button
              disabled={!selected || unchanged}
              onClick={() => {
                onReview(selection);
                setStep('confirm');
              }}
            >
              Review
            </Button>
          </>
        }
      >
        <div className="space-y-4">
          {usageUnavailable ? (
            <InlineError
              errors={[
                `We couldn't load your ${usage.label} usage, so the estimates leave usage out.`,
              ]}
            />
          ) : null}
          <div className="flex justify-end">
            <SegmentedControl
              aria-label="Commitment"
              className="w-fit shrink-0"
              options={termOptions(prepaidDiscountPercent)}
              value={term}
              onChange={setTerm}
              disabled={prepaidLocked}
            />
          </div>

          <RadioGroup
            aria-label="Reservation"
            value={optionId}
            onValueChange={setOptionId}
            className="overflow-hidden rounded-lg border border-border/50"
          >
            <table className="w-full text-sm">
              <thead className="border-b border-border/50 text-xs text-muted-foreground">
                <tr>
                  <th className="p-0">
                    <span className="sr-only">Reservation</span>
                  </th>
                  <th className="w-44 px-1 pb-0 pt-2 font-normal">
                    <div className="rounded-t-md bg-muted/50 px-3 py-2 text-right">
                      Estimated cost
                    </div>
                  </th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border/50">
                {options.map((option) => {
                  const lowering =
                    locked &&
                    !!currentOption &&
                    option.reservedRuns < currentOption.reservedRuns;
                  return (
                    <OptionRow
                      key={option.id}
                      option={option}
                      current={current}
                      term={term}
                      paygEstimateCents={paygEstimateCents}
                      isRecommended={option.id === recommendedOptionId}
                      startsAt={lowering ? current?.lockedUntil : undefined}
                    />
                  );
                })}
              </tbody>
            </table>
          </RadioGroup>

          <div className="flex flex-col gap-3 rounded-lg border border-dashed border-border px-4 py-3 sm:flex-row sm:items-center sm:justify-between">
            <div className="space-y-0.5">
              <p className="text-sm font-medium text-foreground">
                {formatRuns(salesTier.reservedRuns)} runs a month or more
              </p>
              <p className="text-xs text-muted-foreground">
                Dedicated capacity, from{' '}
                {formatDollars(salesTier.fromMonthlyCents)} a month.
              </p>
            </div>
            <Button variant="outline" size="sm" onClick={onContactSales}>
              Talk to us
            </Button>
          </div>

          <p className="text-xs text-muted-foreground">
            Reservations are 12-month commitments. Reserve more at any time;
            reserve less or cancel when the term ends, after which it continues
            month to month. Unused runs don&apos;t roll over.
          </p>
        </div>
      </SetupCard>
    </>
  );
}

function OptionRow({
  option,
  current,
  term,
  paygEstimateCents,
  isRecommended,
  startsAt,
}: {
  option: ReservationOption;
  current?: CurrentReservation;
  term: ReservationTerm;
  paygEstimateCents?: number;
  isRecommended: boolean;
  startsAt?: string;
}) {
  const payg = option.reservedRuns === 0;
  const name = payg
    ? 'Pay as you go'
    : `${formatRuns(option.reservedRuns)} runs`;
  const isCurrent = current?.optionId === option.id;

  return (
    <tr>
      <td className="px-4 py-3">
        <div className="flex min-w-0 flex-col gap-1">
          <span className="flex flex-wrap items-center gap-2">
            <span className="text-sm font-medium text-foreground">
              {payg ? name : `${name} a month`}
            </span>
            {isCurrent && current ? (
              <Badge variant="queued">
                {payg ? 'Current' : `Current, ${formatTerm(current.term)}`}
              </Badge>
            ) : null}
            {isRecommended ? (
              <Badge variant="successful">Best for you</Badge>
            ) : null}
          </span>
          <span className="text-xs text-muted-foreground">
            {startsAt
              ? `Starts ${formatDay(startsAt)}, when your term ends`
              : `${payg ? '' : 'Past that, '}${formatDollars(option.runRateCents)} per million runs, ${formatDollars(option.eventRateCents)} per million events`}
          </span>
        </div>
      </td>

      <PriceCell
        value={option.id}
        label={name}
        breakdown={
          payg
            ? 'usage only'
            : `${formatDollars(option.monthlyBaseCents[term])} base + usage`
        }
        estimateCents={option.monthlyEstimateCents[term]}
        savingsCents={
          payg || paygEstimateCents === undefined
            ? undefined
            : paygEstimateCents - option.monthlyEstimateCents[term]
        }
      />
    </tr>
  );
}

function PriceCell({
  value,
  label,
  breakdown,
  estimateCents,
  savingsCents,
}: {
  value: string;
  label: string;
  breakdown: string;
  estimateCents: number;
  savingsCents?: number;
}) {
  return (
    <td className="h-px p-0">
      <RadioGroupItem
        value={value}
        aria-label={label}
        className="flex h-full w-full flex-col items-end justify-center gap-0.5 px-4 py-3 text-right outline-none transition-colors hover:bg-muted/40 focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-40 disabled:hover:bg-transparent data-[state=checked]:bg-primary/5 data-[state=checked]:ring-1 data-[state=checked]:ring-inset data-[state=checked]:ring-primary"
      >
        <span className="font-medium tabular-nums text-foreground">
          ≈ {formatWholeDollars(estimateCents)}/mo
        </span>
        <span className="whitespace-nowrap text-xs tabular-nums text-muted-foreground">
          {breakdown}
        </span>
        {savingsCents !== undefined && savingsCents >= 100 ? (
          <span className="text-xs font-medium tabular-nums text-green-700 dark:text-green-400">
            Save {formatWholeDollars(savingsCents)}/mo
          </span>
        ) : null}
      </RadioGroupItem>
    </td>
  );
}

function ConfirmStep({
  option,
  term,
  quote,
  accepted,
  onAcceptedChange,
  isSubmitting,
  errors,
  onBack,
  onConfirm,
}: {
  option: ReservationOption;
  term: ReservationTerm;
  quote?: ReservationQuote | null;
  accepted: boolean;
  onAcceptedChange: (accepted: boolean) => void;
  isSubmitting: boolean;
  errors: string[];
  onBack: () => void;
  onConfirm: () => void;
}) {
  const payg = option.reservedRuns === 0;
  const ready = !!quote;

  return (
    <>
      <DialogTitle className="sr-only">Review reservation</DialogTitle>
      <SetupCard
        className="max-w-none"
        title={
          payg
            ? 'Switch to pay as you go'
            : `Reserve ${formatRuns(option.reservedRuns)} runs a month`
        }
        description={
          <DialogDescription>
            {payg
              ? 'Your reservation ends and usage is billed at pay-as-you-go rates.'
              : 'Check the charges, then confirm.'}
          </DialogDescription>
        }
        footer={
          <>
            <Button variant="outline" onClick={onBack} disabled={isSubmitting}>
              Back
            </Button>
            <Button
              onClick={onConfirm}
              disabled={!ready || isSubmitting || (!payg && !accepted)}
            >
              {isSubmitting ? <Spinner /> : null}
              {payg ? 'Switch to pay as you go' : 'Confirm reservation'}
            </Button>
          </>
        }
      >
        <div className="space-y-5">
          <dl className="divide-y divide-border/50 rounded-lg border border-border/50 text-sm">
            {!payg && (
              <SummaryRow label="Term">
                {term === 'prepaid_annual'
                  ? 'Pre-paid Annual, billed once for the year'
                  : 'Annual, billed monthly'}
              </SummaryRow>
            )}
            <SummaryRow label="Takes effect">
              {ready ? (
                quote.effectiveAt ? (
                  formatDay(quote.effectiveAt)
                ) : (
                  'Today'
                )
              ) : (
                <Skeleton className="h-4 w-24" />
              )}
            </SummaryRow>
            {!payg && (
              <SummaryRow
                label={
                  ready && quote.dueTodayCents < 0
                    ? 'Credited to your next invoice'
                    : 'Due today'
                }
              >
                {ready ? (
                  formatDollars(Math.abs(quote.dueTodayCents))
                ) : (
                  <Skeleton className="h-4 w-16" />
                )}
              </SummaryRow>
            )}
            {!payg && (
              <SummaryRow label="Then">
                {!ready ? (
                  <Skeleton className="h-4 w-28" />
                ) : term === 'prepaid_annual' && quote.commitmentEndsAt ? (
                  `${formatDollars(option.monthlyBaseCents.annual)} a month from ${formatDay(quote.commitmentEndsAt)}`
                ) : (
                  `${formatDollars(quote.recurringCents)} a ${quote.recurringInterval}`
                )}
              </SummaryRow>
            )}
            <SummaryRow label={payg ? 'Usage' : 'Past the reservation'}>
              {formatDollars(option.runRateCents)} per million runs,{' '}
              {formatDollars(option.eventRateCents)} per million events
            </SummaryRow>
            {!payg && quote?.commitmentEndsAt ? (
              <SummaryRow label="Committed until">
                {formatDay(quote.commitmentEndsAt)}
              </SummaryRow>
            ) : null}
          </dl>

          {!payg && (
            <div className="flex items-start gap-3">
              <Checkbox
                id="reservation-terms"
                checked={accepted}
                onCheckedChange={(checked) =>
                  onAcceptedChange(checked === true)
                }
                className="mt-0.5"
              />
              <Label
                htmlFor="reservation-terms"
                className="font-normal leading-snug text-muted-foreground"
              >
                I understand the base is charged whether or not the runs are
                used
                {quote?.commitmentEndsAt
                  ? `, and that I'm committed until ${formatDay(quote.commitmentEndsAt)}`
                  : ''}
                .
              </Label>
            </div>
          )}

          <InlineError errors={errors} />
        </div>
      </SetupCard>
    </>
  );
}

function SummaryRow({
  label,
  children,
}: {
  label: string;
  children: React.ReactNode;
}) {
  return (
    <div className="flex items-center justify-between gap-4 px-4 py-2.5">
      <dt className="text-muted-foreground">{label}</dt>
      <dd className="text-right font-medium tabular-nums text-foreground">
        {children}
      </dd>
    </div>
  );
}
