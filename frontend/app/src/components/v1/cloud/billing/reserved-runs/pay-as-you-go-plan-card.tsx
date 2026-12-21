import { formatInvoiceAmount } from '../invoice-formatters';
import { formatDay, formatDollars, formatRuns, formatTerm } from './format';
import type { ReservationTerm } from './types';
import { Button } from '@/components/v1/ui/button';
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from '@/components/v1/ui/card';
import { Spinner } from '@/components/v1/ui/loading';

export interface PlanReservation {
  reservedRuns: number;
  monthlyBaseCents?: number;
  term: ReservationTerm;
  lockedUntil?: string;
}

export interface PayAsYouGoPlanCardProps {
  periodToDateCents?: number;
  currency?: string;
  nextChargeAt?: string;
  endsAt?: string;
  reservation?: PlanReservation;
  onReserve?: () => void;
  reserveLoading?: boolean;
  onManageBilling: () => void;
  onViewBreakdown: () => void;
}

export function PayAsYouGoPlanCard({
  periodToDateCents,
  currency,
  nextChargeAt,
  endsAt,
  reservation,
  onReserve,
  reserveLoading = false,
  onManageBilling,
  onViewBreakdown,
}: PayAsYouGoPlanCardProps) {
  return (
    <Card
      variant="light"
      className="bg-transparent ring-1 ring-border/50 border-none"
    >
      <CardHeader className="flex flex-row items-center justify-between space-y-0 border-b border-border/50 p-4">
        <CardTitle className="font-mono text-xs font-normal uppercase tracking-wider text-muted-foreground">
          Current Plan
        </CardTitle>
        <div className="flex items-center gap-2">
          {onReserve ? (
            <Button
              variant="outline"
              size="sm"
              onClick={onReserve}
              disabled={reserveLoading}
            >
              {reserveLoading ? (
                <Spinner />
              ) : reservation ? (
                'Change reservation'
              ) : (
                'Reserve runs'
              )}
            </Button>
          ) : null}
          <Button variant="outline" size="sm" onClick={onManageBilling}>
            Manage Billing
          </Button>
        </div>
      </CardHeader>
      <CardContent className="space-y-4 p-4">
        <div className="flex items-center justify-between gap-4">
          <div className="min-w-0">
            <p className="text-lg font-semibold text-foreground">
              Pay as you go
            </p>
            <p className="mt-1 text-sm text-muted-foreground">
              {reservation ? (
                <ReservationLine reservation={reservation} />
              ) : (
                'No reservation. Usage billed at standard rates.'
              )}
            </p>
            {endsAt ? (
              <p className="mt-1 text-sm text-muted-foreground">
                Service ends on {formatDay(endsAt)}
              </p>
            ) : null}
          </div>
          <div className="shrink-0 text-right">
            {periodToDateCents !== undefined ? (
              <>
                <span className="text-2xl font-bold tabular-nums text-foreground">
                  {formatInvoiceAmount(periodToDateCents, currency)}
                </span>
                <p className="mt-1 text-sm text-muted-foreground">
                  billing period to date
                </p>
              </>
            ) : (
              <p className="text-sm text-muted-foreground">
                Pay only for what you use
              </p>
            )}
          </div>
        </div>
        {nextChargeAt ? (
          <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
            <p className="text-sm text-muted-foreground">
              Next charge {formatDay(nextChargeAt)}
            </p>
            <Button
              variant="link"
              size="sm"
              className="h-auto justify-start p-0 sm:justify-end"
              onClick={onViewBreakdown}
            >
              View breakdown
            </Button>
          </div>
        ) : null}
      </CardContent>
    </Card>
  );
}

function ReservationLine({ reservation }: { reservation: PlanReservation }) {
  return (
    <>
      <span className="font-medium text-foreground">
        {formatRuns(reservation.reservedRuns)} runs reserved
      </span>{' '}
      ·{' '}
      {reservation.monthlyBaseCents === undefined
        ? ''
        : `${formatDollars(reservation.monthlyBaseCents)}/mo, `}
      {formatTerm(reservation.term)}
      {reservation.lockedUntil
        ? ` · committed until ${formatDay(reservation.lockedUntil)}`
        : null}
    </>
  );
}
