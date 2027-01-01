import { takeFragmentToken } from '../pages/auth/magic-link/magic-link';

function captureYCDealToken(): string | null {
  // Support deployments served under a base path and the router's trailing slash.
  if (!/\/yc\/?$/.test(window.location.pathname)) {
    return null;
  }

  const { token, urlWithoutFragment } = takeFragmentToken(window.location.href);
  if (window.location.hash) {
    window.history.replaceState(window.history.state, '', urlWithoutFragment);
  }
  return token;
}

// Keep the credential in memory across lazy loading and React remounts. The
// fragment is stripped from the address bar on the way, so the token does not
// sit in history or get copied out of the URL bar.
//
// It is a live binding rather than a constant so the page can drop it once the
// link has been used: nothing that stays loaded needs it afterwards.
export let initialYCDealToken = captureYCDealToken();

// Forgets the captured token. Called once the claim it belongs to has been
// answered, so a long-lived tab does not keep holding it.
export function clearInitialYCDealToken() {
  initialYCDealToken = null;
}
