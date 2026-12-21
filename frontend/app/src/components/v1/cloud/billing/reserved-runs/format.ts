import type { ReservationTerm } from './types';

const usd = new Intl.NumberFormat('en-US', {
  style: 'currency',
  currency: 'USD',
  maximumFractionDigits: 0,
});

const usdCents = new Intl.NumberFormat('en-US', {
  style: 'currency',
  currency: 'USD',
});

export function formatDollars(cents: number): string {
  return cents % 100 === 0
    ? usd.format(cents / 100)
    : usdCents.format(cents / 100);
}

export function formatWholeDollars(cents: number): string {
  return usd.format(Math.round(cents / 100));
}

export function formatRuns(runs: number): string {
  if (runs >= 1_000_000_000) {
    return `${runs / 1_000_000_000}B`;
  }
  if (runs >= 1_000_000) {
    return `${Math.round(runs / 100_000) / 10}M`;
  }
  return new Intl.NumberFormat('en-US').format(runs);
}

export function formatDay(value: string): string {
  return new Date(value).toLocaleDateString('en-US', {
    year: 'numeric',
    month: 'short',
    day: 'numeric',
  });
}

export function formatTerm(term: ReservationTerm): string {
  return term === 'prepaid_annual' ? 'pre-paid annual' : 'annual';
}
