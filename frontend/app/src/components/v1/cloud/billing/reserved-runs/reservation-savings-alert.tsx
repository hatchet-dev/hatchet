import { formatRuns, formatWholeDollars } from './format';
import { Alert, AlertDescription, AlertTitle } from '@/components/v1/ui/alert';
import { Button } from '@/components/v1/ui/button';
import { Cross2Icon } from '@radix-ui/react-icons';

export interface ReservationSavingsAlertProps {
  reservedRuns: number;
  savingsCents: number;
  periodLabel: string;
  onReview: () => void;
  onDismiss?: () => void;
}

export function ReservationSavingsAlert({
  reservedRuns,
  savingsCents,
  periodLabel,
  onReview,
  onDismiss,
}: ReservationSavingsAlertProps) {
  return (
    <Alert variant="info" className="flex items-start gap-4 pr-3">
      <div className="min-w-0 flex-1">
        <AlertTitle>
          Save {formatWholeDollars(savingsCents)} a month by reserving runs
        </AlertTitle>
        <AlertDescription className="text-muted-foreground">
          At your {periodLabel} usage, a {formatRuns(reservedRuns)} reservation
          would have cost {formatWholeDollars(savingsCents)} less than pay as
          you go.
        </AlertDescription>
      </div>
      <div className="flex shrink-0 items-center gap-1">
        <Button size="sm" variant="outline" onClick={onReview}>
          See options
        </Button>
        {onDismiss ? (
          <Button
            size="icon"
            variant="ghost"
            aria-label="Dismiss"
            onClick={onDismiss}
          >
            <Cross2Icon className="h-4 w-4" />
          </Button>
        ) : null}
      </div>
    </Alert>
  );
}
