const SKIP_PREFIX = 'hatchet:domain-redirect-skip:';

export function domainRedirectSkipStorageKey(targetOrigin: string): string {
  return `${SKIP_PREFIX}${targetOrigin}`;
}

export function parseRedirectFrontendOrigin(raw: string): URL | null {
  const trimmed = raw.trim();
  if (!trimmed) {
    return null;
  }
  try {
    if (trimmed.includes('://')) {
      return new URL(trimmed);
    }
    return new URL(`https://${trimmed}`);
  } catch {
    return null;
  }
}

export function buildRedirectFrontendHref(
  targetOrigin: URL,
  loc: Pick<Location, 'pathname' | 'search' | 'hash'>,
  savedTarget?: string | null,
): string {
  // Signed-out visitors are sent to the login page before they can act on the
  // modal, and session storage does not follow them to the new origin.
  const path =
    loc.pathname.startsWith('/auth/') && savedTarget?.startsWith('/')
      ? savedTarget
      : `${loc.pathname}${loc.search}${loc.hash}`;

  return new URL(`${targetOrigin.origin}${path}`).href;
}
