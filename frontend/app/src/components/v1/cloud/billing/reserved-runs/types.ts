export type ReservationTerm = 'annual' | 'prepaid_annual';

export interface ReservationOption {
  id: string;
  reservedRuns: number;
  monthlyBaseCents: Record<ReservationTerm, number>;
  runRateCents: number;
  eventRateCents: number;
  monthlyEstimateCents: Record<ReservationTerm, number>;
}

export interface CurrentReservation {
  optionId: string;
  term: ReservationTerm;
  lockedUntil?: string;
}

export interface ReservationSelection {
  optionId: string;
  term: ReservationTerm;
}

export interface ReservationQuote {
  dueTodayCents: number;
  recurringCents: number;
  recurringInterval: 'month' | 'year';
  effectiveAt?: string;
  commitmentEndsAt?: string;
}

export interface UsagePeriod {
  label: string;
  runs: number;
  events: number;
}

export interface AddOn {
  id: string;
  name: string;
  description: string;
  priceCents: number;
  isActive: boolean;
}
