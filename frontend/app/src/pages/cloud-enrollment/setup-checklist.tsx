import type { EnrollmentStatus } from './api';
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/v1/ui/table';
import { cn } from '@/lib/utils';
import {
  CircleAlert,
  Clock3,
  Loader2,
  Square,
  SquareCheck,
} from 'lucide-react';

const indicators = {
  complete: {
    icon: SquareCheck,
    label: 'Complete',
    color: 'text-green-600 dark:text-green-400',
  },
  active: {
    icon: Loader2,
    label: 'In progress',
    color: 'motion-safe:animate-spin',
  },
  pending: {
    icon: Square,
    label: 'Pending',
    color: 'text-muted-foreground/60',
  },
  waiting: { icon: Clock3, label: 'Waiting', color: 'text-muted-foreground' },
  blocked: {
    icon: CircleAlert,
    label: 'Needs attention',
    color: 'text-destructive',
  },
} as const;
type StepState = keyof typeof indicators;

const browserStates = {
  checking: 'active',
  verified: 'complete',
  open: 'pending',
  prompt: 'waiting',
  missing: 'waiting',
  denied: 'blocked',
  failed: 'blocked',
} as const;
export type BrowserState = keyof typeof browserStates;

const steps = [
  'Approve installation',
  'Restart API with token',
  'Import tenants and access',
  'Connect to Cloud',
  'Verify browser access',
] as const;

type Phase = Exclude<EnrollmentStatus['status'], 'connected' | 'cancelled'>;
const phases: Record<Phase, [number, StepState]> = {
  waiting: [1, 'waiting'],
  expired: [1, 'blocked'],
  importing: [2, 'active'],
  conflict: [2, 'blocked'],
  bound: [3, 'active'],
};

type ChecklistProps =
  { status: Phase } | { status: 'connected'; browser: BrowserState };

export function SetupChecklist(props: ChecklistProps) {
  const [currentStep, currentState] =
    props.status === 'connected'
      ? ([steps.length - 1, browserStates[props.browser]] as const)
      : phases[props.status];
  return (
    <div className="overflow-hidden rounded-md border" aria-live="polite">
      <Table
        aria-label="Installation setup progress"
        className="table-fixed text-xs sm:text-sm"
      >
        <colgroup>
          <col />
          <col className="w-24 sm:w-32" />
        </colgroup>
        <TableHeader className="sr-only">
          <TableRow>
            <TableHead>Step</TableHead>
            <TableHead>Status</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {steps.map((label, index) => {
            const state =
              index < currentStep
                ? 'complete'
                : index === currentStep
                  ? currentState
                  : 'pending';
            const { icon: Icon, label: statusText, color } = indicators[state];
            const current = index === currentStep && state !== 'complete';
            return (
              <TableRow
                key={label}
                aria-current={current ? 'step' : undefined}
                className={cn(
                  'hover:bg-transparent',
                  current && 'bg-muted/50 hover:bg-muted/50',
                )}
              >
                <th
                  scope="row"
                  className={cn(
                    'py-2.5 pl-2 pr-1 text-left font-normal sm:px-3',
                    current && 'font-medium',
                    !current && state === 'pending' && 'text-muted-foreground',
                  )}
                >
                  <span className="flex items-center gap-2 sm:gap-2.5">
                    <Icon
                      aria-hidden
                      className={cn('size-4 shrink-0', color)}
                    />
                    {label}
                  </span>
                </th>
                <TableCell
                  className={cn(
                    'pl-0 pr-2 text-right text-xs text-muted-foreground sm:px-3',
                    state === 'active' && 'text-foreground',
                    state === 'blocked' && 'text-destructive',
                  )}
                >
                  {statusText}
                </TableCell>
              </TableRow>
            );
          })}
        </TableBody>
      </Table>
    </div>
  );
}
