import RelativeDate from '@/components/v1/molecules/relative-date';
import { useTimestampFormat } from '@/hooks/use-timestamp-format';
import { cn } from '@/lib/utils';
import type { Column } from '@tanstack/react-table';
import { format, isValid, parseISO } from 'date-fns';

const ZERO_DATE = '0001-01-01T00:00:00Z';

export const timestampColumnMeta = { timestamp: true } as const;

export function isTimestampColumn<TData>(column: Column<TData>) {
  return (
    (column.columnDef.meta as { timestamp?: boolean } | undefined)
      ?.timestamp === true
  );
}

export function DataTableTimestamp({
  date,
  future,
  className,
}: {
  date?: Date | string;
  future?: boolean;
  className?: string;
}) {
  const [timestampFormat] = useTimestampFormat();

  if (timestampFormat === 'relative') {
    return <RelativeDate date={date} future={future} />;
  }

  if (!date || date === ZERO_DATE) {
    return null;
  }

  const parsed = typeof date === 'string' ? parseISO(date) : date;
  if (!isValid(parsed)) {
    return null;
  }

  return (
    <span className={cn('whitespace-nowrap tabular-nums', className)}>
      {format(parsed, 'yyyy-MM-dd HH:mm:ss.SSS')}
    </span>
  );
}
