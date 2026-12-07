import { Button } from './button';
import { cn } from '@/lib/utils';

export interface SegmentedControlOption<T extends string> {
  value: T;
  label: string;
}

interface SegmentedControlProps<T extends string> {
  options: SegmentedControlOption<T>[];
  value: T;
  onChange: (value: T) => void;
  disabled?: boolean;
  className?: string;
  'aria-label'?: string;
  'aria-labelledby'?: string;
}

export function SegmentedControl<T extends string>({
  options,
  value,
  onChange,
  disabled,
  className,
  ...aria
}: SegmentedControlProps<T>) {
  return (
    <div
      role="group"
      {...aria}
      className={cn(
        'flex w-full gap-0.5 rounded-md border bg-muted p-0.5',
        className,
      )}
    >
      {options.map((option) => {
        const selected = value === option.value;
        return (
          <Button
            key={option.value}
            type="button"
            variant="ghost"
            size="xs"
            disabled={disabled}
            aria-pressed={selected}
            onClick={() => onChange(option.value)}
            className={cn(
              'h-6 flex-1 rounded px-2 text-xs font-normal text-muted-foreground hover:bg-transparent hover:text-foreground focus-visible:ring-1 focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-60',
              selected &&
                'bg-background text-foreground shadow-sm hover:bg-background',
            )}
          >
            {option.label}
          </Button>
        );
      })}
    </div>
  );
}
