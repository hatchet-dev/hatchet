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
export const initialYCDealToken = captureYCDealToken();
