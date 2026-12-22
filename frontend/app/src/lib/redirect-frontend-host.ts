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
  if (loc.pathname.startsWith('/auth/') && savedTarget?.startsWith('/')) {
    return new URL(`${targetOrigin.origin}${savedTarget}`).href;
  }

  const target = new URL(targetOrigin.origin);
  target.pathname = loc.pathname;
  target.search = loc.search;
  target.hash = loc.hash;
  return target.href;
}

export function enrollmentDashboardUrl(
  frontendUrl: string,
  loc: Pick<Location, 'origin' | 'pathname'>,
  basePath = '/',
): URL | null {
  const target = parseRedirectFrontendOrigin(frontendUrl);
  if (
    !target ||
    target.protocol !== 'https:' ||
    target.origin === loc.origin ||
    target.origin !== frontendUrl ||
    target.hostname.includes('*')
  ) {
    return null;
  }

  // Tenant IDs survive import. Auth, setup, query parameters and fragments
  // belong to the old installation and can contain one-time credentials.
  const path = loc.pathname.startsWith(`${basePath}/`)
    ? loc.pathname.slice(basePath.length)
    : loc.pathname;
  if (
    /^\/tenants\/[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}(?:\/|$)/i.test(
      path,
    ) &&
    !/\/settings\/cloud-enrollment(?:\/|$)/i.test(path)
  ) {
    target.pathname = path;
  }
  return target;
}
