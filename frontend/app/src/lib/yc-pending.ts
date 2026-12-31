import { config } from '@/config';

// A hint that this browser is carrying a YC deal, so the app can resume the
// onboarding after a sign-out and sign-in without asking the control plane on
// every page load. The deal itself lives in an HttpOnly cookie; this is only a
// marker, and a missing or stale one costs nothing more than the flow not
// resuming by itself.
const KEY = 'ycDealPending';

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
  } catch {
    // Nothing to clean up if storage is unavailable.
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
