import { config } from '@/config';

// A hint that this browser is carrying a YC deal, so the app can resume the
// onboarding after a sign-out and sign-in without asking the control plane on
// every page load. The deal itself lives in an HttpOnly cookie; this is only a
// marker, and a missing or stale one costs nothing more than the flow not
// resuming by itself.
const KEY = 'ycDealPending';

// The organization a card checkout was started for. Coming back from that
// checkout applies the deal without asking again, so what is applied has to be
// what this browser chose: a link someone else crafted carrying ?apply=<org>
// would otherwise spend a one-time deal on an organization the redeemer never
// picked.
const CHECKOUT_KEY = 'ycDealCheckoutOrganization';

export function markYCDealPending() {
  try {
    localStorage.setItem(KEY, '1');
  } catch {
    // Private windows and blocked site data: the flow still works from the
    // link and from /onboarding/yc directly.
  }
}

export function clearYCDealPending() {
  try {
    localStorage.removeItem(KEY);
    localStorage.removeItem(CHECKOUT_KEY);
  } catch {
    // Nothing to clean up if storage is unavailable.
  }
}

// Records the organization this browser is about to start a card checkout for.
export function markYCCheckoutStarted(organizationId: string) {
  try {
    localStorage.setItem(CHECKOUT_KEY, organizationId);
  } catch {
    // Without storage the return trip just shows the picker again.
  }
}

// The organization a checkout was started for, if this browser started one.
export function getYCCheckoutOrganization(): string | undefined {
  try {
    return localStorage.getItem(CHECKOUT_KEY) ?? undefined;
  } catch {
    return undefined;
  }
}

export function hasYCDealPending(): boolean {
  try {
    return localStorage.getItem(KEY) === '1';
  } catch {
    return false;
  }
}

// Resume only when the app is entered at its root, which is where every login
// path lands. Redirecting from deeper routes would hijack ordinary navigation
// for as long as the deal sits unapplied.
export function shouldResumeYCDeal(pathname: string): boolean {
  if (!hasYCDealPending()) {
    return false;
  }

  const base = config.BASE_PATH.replace(/\/$/, '');

  return pathname === base || pathname === `${base}/`;
}
