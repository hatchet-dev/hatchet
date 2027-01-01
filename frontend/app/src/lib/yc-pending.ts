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

// What a card checkout was started for: the organization picked, and the deal
// it was picked for. Both are checked on the way back, because the deal cookie
// is shared across tabs: claiming a second deal in another tab while a
// checkout is open would otherwise let the return apply the newer deal to the
// organization the older one chose.
export type YCCheckout = {
  organization: string;
  redemption: string;
};

export function markYCCheckoutStarted(checkout: YCCheckout) {
  try {
    localStorage.setItem(CHECKOUT_KEY, JSON.stringify(checkout));
  } catch {
    // Without storage the return trip just shows the picker again.
  }
}

// The checkout this browser started, if it started one.
export function getYCCheckout(): YCCheckout | undefined {
  let raw: string | null;

  try {
    raw = localStorage.getItem(CHECKOUT_KEY);
  } catch {
    return undefined;
  }

  if (!raw) {
    return undefined;
  }

  try {
    const parsed: unknown = JSON.parse(raw);

    if (
      parsed &&
      typeof parsed === 'object' &&
      'organization' in parsed &&
      'redemption' in parsed &&
      typeof parsed.organization === 'string' &&
      typeof parsed.redemption === 'string'
    ) {
      return {
        organization: parsed.organization,
        redemption: parsed.redemption,
      };
    }
  } catch {
    // A value from an older build, or a half-written one.
  }

  return undefined;
}

// Whether a returning checkout is the one this browser started, for the deal
// it was started for.
export function isResumableYCCheckout(
  organizationId: string | null,
  redemptionId: string,
): boolean {
  if (!organizationId || !redemptionId) {
    return false;
  }

  const checkout = getYCCheckout();

  return (
    checkout?.organization === organizationId &&
    checkout.redemption === redemptionId
  );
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
