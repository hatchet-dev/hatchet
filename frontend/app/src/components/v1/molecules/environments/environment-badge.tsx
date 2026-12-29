import { isEnvironmentColor } from '@/lib/environments';
import { cn } from '@/lib/utils';
import type { CSSProperties } from 'react';

export type EnvironmentBadgeValue = {
  name: string;
  shortName: string;
  color: string;
};

const FALLBACK_COLOR = '#64748b';

export function EnvironmentBadge({
  environment,
  className,
}: {
  environment?: EnvironmentBadgeValue;
  className?: string;
}) {
  if (!environment) {
    return (
      <span
        className={cn(
          'inline-flex w-[34px] shrink-0 items-center justify-center',
          className,
        )}
        title="No environment"
      >
        <span className="size-2 rounded-full bg-muted-foreground/50" />
        <span className="sr-only">No environment</span>
      </span>
    );
  }

  const color = isEnvironmentColor(environment.color)
    ? environment.color
    : FALLBACK_COLOR;

  const style: CSSProperties & Record<'--environment-color', string> = {
    '--environment-color': color,
  };

  return (
    <span
      title={environment.name}
      style={style}
      className={cn(
        'inline-flex w-[34px] shrink-0 items-center justify-center rounded-[3px] text-[9.5px] font-semibold leading-4 tracking-[0.05em]',
        'bg-[color-mix(in_srgb,var(--environment-color)_20%,transparent)]',
        'text-[color-mix(in_srgb,var(--environment-color)_55%,black)] dark:text-[color-mix(in_srgb,var(--environment-color)_45%,white)]',
        className,
      )}
    >
      <span aria-hidden>{environment.shortName}</span>
      <span className="sr-only">{environment.name}</span>
    </span>
  );
}
