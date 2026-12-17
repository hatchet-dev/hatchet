import type { APIErrors } from './api/generated/data-contracts';
import { clsx } from 'clsx';
import type { ClassValue } from 'clsx';
import ms from 'ms';
import type { CSSProperties } from 'react';
import { twMerge } from 'tailwind-merge';

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs));
}

export function lookup<V>(
  table: Readonly<Record<string, V>>,
  key: string,
): V | undefined {
  return Object.hasOwn(table, key) ? table[key] : undefined;
}

export function cssVariables(
  variables: Record<`--${string}`, string | number | undefined>,
): CSSProperties {
  return variables;
}

export function isKeyOf<T extends object>(
  table: T,
  key: string,
): key is Extract<keyof T, string> {
  return Object.hasOwn(table, key);
}

export function isOneOf<T extends string>(
  options: readonly T[],
  value: string,
): value is T {
  return options.some((option) => option === value);
}

export function toStringArray(value: unknown): string[] {
  if (Array.isArray(value)) {
    return value.filter((v): v is string => typeof v === 'string');
  }
  return typeof value === 'string' && value ? [value] : [];
}

export function parseJsonObject(text: string): object {
  const parsed: unknown = JSON.parse(text);
  if (typeof parsed !== 'object' || parsed === null) {
    throw new SyntaxError('Expected a JSON object');
  }
  return parsed;
}

export function getFieldErrors(apiErrors: APIErrors) {
  const fieldErrors: Record<string, string> = {};

  if (!apiErrors.errors) {
    return fieldErrors;
  }

  for (const error of apiErrors.errors) {
    if (error.field && error.description) {
      fieldErrors[error.field] = error.description;
    }
  }

  return fieldErrors;
}

export function capitalize(s: string) {
  if (!s) {
    return '';
  } else if (s.length === 0) {
    return s;
  } else if (s.length === 1) {
    return s.charAt(0).toUpperCase();
  }

  return s.charAt(0).toUpperCase() + s.slice(1).toLowerCase();
}

export function relativeDate(date?: string | number) {
  if (!date) {
    return 'N/A';
  }

  const rtf = new Intl.RelativeTimeFormat('en', {
    localeMatcher: 'best fit', // other values: "lookup"
    numeric: 'auto', // other values: "auto"
    style: 'long', // other values: "short" or "narrow"
  });

  const time = timeFrom(date);
  if (!time) {
    return 'N/A';
  }

  let value = time.time;

  if (time.when === 'past') {
    value = -value;
  }

  return capitalize(rtf.format(value, time.unitOfTime));
}

interface RelativeTime {
  when: 'past' | 'now' | 'future';
  unitOfTime: Intl.RelativeTimeFormatUnit;
  time: number;
}

function timeFrom(time: string | number, secondTime?: string | number) {
  // Get timestamps
  const unixTime = new Date(time).getTime();
  if (!unixTime) {
    return;
  }

  let now = new Date().getTime();

  if (secondTime) {
    now = new Date(secondTime).getTime();
  }

  // Calculate difference
  let difference = unixTime / 1000 - now / 1000;

  // Setup return object
  const tfn: RelativeTime = {
    when: 'now',
    unitOfTime: 'seconds',
    time: 0,
  };

  // Check if time is in the past, present, or future
  if (difference > 0) {
    tfn.when = 'future';
  } else if (difference < -1) {
    tfn.when = 'past';
  }

  // Convert difference to absolute
  difference = Math.abs(difference);

  // Calculate time unit
  if (difference / (60 * 60 * 24 * 365) > 1) {
    // Years
    tfn.unitOfTime = 'years';
    tfn.time = Math.floor(difference / (60 * 60 * 24 * 365));
  } else if (difference / (60 * 60 * 24 * 45) > 1) {
    // Months
    tfn.unitOfTime = 'months';
    tfn.time = Math.floor(difference / (60 * 60 * 24 * 45));
  } else if (difference / (60 * 60 * 24) > 1) {
    // Days
    tfn.unitOfTime = 'days';
    tfn.time = Math.floor(difference / (60 * 60 * 24));
  } else if (difference / (60 * 60) > 1) {
    // Hours
    tfn.unitOfTime = 'hours';
    tfn.time = Math.floor(difference / (60 * 60));
  } else if (difference / 60 > 1) {
    // Minutes
    tfn.unitOfTime = 'minutes';
    tfn.time = Math.floor(difference / 60);
  } else {
    // Seconds
    tfn.unitOfTime = 'seconds';
    tfn.time = Math.floor(difference);
  }

  // Return time from now data
  return tfn;
}

export function formatDuration(ms: number): string {
  if (ms < 0) {
    return '0s';
  }

  if (ms < 1000) {
    return `${ms}ms`;
  } else if (ms < 60_000) {
    return `${(ms / 1000).toFixed(1)}s`;
  } else if (ms < 3_600_000) {
    return `${Math.floor(ms / 60_000)}m ${Math.floor((ms % 60_000) / 1000)}s`;
  } else {
    const hours = Math.floor(ms / 3_600_000);
    const minutes = Math.floor((ms % 3_600_000) / 60_000);
    const seconds = Math.floor((ms % 60_000) / 1000);
    return `${hours}h ${minutes}m ${seconds}s`;
  }
}

export const emptyGolangUUID = '00000000-0000-0000-0000-000000000000';

// JSON escapes line breaks inside strings, so a stack trace nested in a JSON
// error renders as one long line. This pretty-prints JSON errors and turns
// `\n` escapes inside string values into real line breaks. The result is for
// reading only and is not always valid JSON.
interface FormattedError {
  code: string;
  language: 'json' | 'text';
}

export function formatErrorForDisplay(error: string): FormattedError {
  let parsed: unknown;

  try {
    parsed = JSON.parse(error);
  } catch {
    return { code: error, language: 'text' };
  }

  if (parsed === null || typeof parsed !== 'object') {
    return { code: error, language: 'text' };
  }

  const code = JSON.stringify(parsed, null, 2).replaceAll(
    /"(?:[^"\\]|\\.)*"/g,
    (literal) =>
      literal.replaceAll(/\\(.)/g, (escape, char) =>
        char === 'n' ? '\n' : escape,
      ),
  );

  return { code, language: 'json' };
}

export function parseDuration(input: string): number | null {
  const s = input.trim();
  if (!s) {
    return null;
  }
  if (s === '-1') {
    return -1;
  }
  const parts = s.match(/\d+\s*[a-z]+/gi);
  if (!parts) {
    return null;
  }
  let total = 0;
  for (const part of parts) {
    // oxlint-disable-next-line typescript/no-unsafe-type-assertion -- ms parses any string and returns NaN for an unknown unit, which is checked below
    const result = ms(part.replaceAll(/\s/g, '') as ms.StringValue);
    if (typeof result !== 'number' || Number.isNaN(result)) {
      return null;
    }
    total += result;
  }
  return total > 0 ? total : null;
}

export function msToDurationString(value: number): string {
  if (value <= 0) {
    return '';
  }
  let rem = value;
  const d = Math.floor(rem / 86_400_000);
  rem -= d * 86_400_000;
  const h = Math.floor(rem / 3_600_000);
  rem -= h * 3_600_000;
  const m = Math.floor(rem / 60_000);
  rem -= m * 60_000;
  const s = Math.floor(rem / 1000);
  rem -= s * 1000;
  return [
    d && `${d}d`,
    h && `${h}h`,
    m && `${m}m`,
    s && `${s}s`,
    rem && `${rem}ms`,
  ]
    .filter(Boolean)
    .join('');
}
