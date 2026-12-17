import {
  isBeforeRetention,
  isTimeWindowOutsideRetention,
  isTimeWindowPreset,
} from '@/lib/utils/retention';
import type { TimeWindowPreset } from '@/lib/utils/retention';
import { useCallback, useMemo, useState } from 'react';

export type RetentionAttempt =
  { kind: 'preset'; window: TimeWindowPreset } | { kind: 'since'; date: Date };

export function useRetentionGate(period?: string) {
  const [attempt, setAttempt] = useState<RetentionAttempt | null>(null);

  const close = useCallback(() => setAttempt(null), []);

  const blockSince = useCallback((date: Date) => {
    setAttempt({ kind: 'since', date });
  }, []);

  const tryTimeWindow = useCallback(
    (timeWindow: string, apply: () => void) => {
      if (
        period &&
        isTimeWindowPreset(timeWindow) &&
        isTimeWindowOutsideRetention(timeWindow, period)
      ) {
        setAttempt({
          kind: 'preset',
          window: timeWindow,
        });
        return false;
      }
      apply();
      return true;
    },
    [period],
  );

  const trySince = useCallback(
    (iso: string | undefined, apply: () => void) => {
      if (iso && period && isBeforeRetention(iso, period)) {
        setAttempt({ kind: 'since', date: new Date(iso) });
        return false;
      }
      apply();
      return true;
    },
    [period],
  );

  return useMemo(
    () => ({
      attempt,
      close,
      blockSince,
      tryTimeWindow,
      trySince,
      period,
    }),
    [attempt, close, blockSince, tryTimeWindow, trySince, period],
  );
}
