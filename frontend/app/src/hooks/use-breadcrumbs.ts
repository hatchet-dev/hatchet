import useControlPlane from '@/hooks/use-control-plane';
import { useTenantDetails } from '@/hooks/use-tenant';
import { useTenantHomeRoute } from '@/hooks/use-tenant-home-route';
import type { BreadcrumbItem } from '@/lib/breadcrumbs';
import { generateBreadcrumbs } from '@/lib/breadcrumbs';
import { useLocation, useParams, useRouterState } from '@tanstack/react-router';

export function useBreadcrumbs(): BreadcrumbItem[] {
  const location = useLocation();
  // Use non-strict params so breadcrumb generation works outside tenant routes
  // (e.g., onboarding/auth pages) without throwing.
  const params = useParams({ strict: false });

  const cleanParams = Object.entries(params).reduce(
    (acc, [key, value]) => {
      if (value !== undefined) {
        acc[key] = value;
      }

      return acc;
    },
    {} as Record<string, string>,
  );
  const { isControlPlaneEnabled } = useControlPlane();

  // Get tenant ID and home route at the top level (before any conditional returns).
  // Organization routes have no `tenant` URL param, so fall back to the active
  // tenant resolved from app context to keep the Home crumb pointing somewhere
  // sensible.
  const { tenantId: activeTenantId } = useTenantDetails();
  const tenantId = cleanParams.tenant ?? activeTenantId;
  const { homeRoute } = useTenantHomeRoute(tenantId);

  // Check if we're on a tenant route but no child route matched
  // When on a 404 page under /tenants/:tenant/*, the matches will only include
  // the tenant route itself, not any child routes
  const isOnTenantRoute = useRouterState({
    select: (state) =>
      state.matches.some((match) => match.routeId === '/tenants/$tenant'),
  });
  const matchCount = useRouterState({
    select: (state) => state.matches.length,
  });

  const pathSegments = location.pathname.split('/').filter(Boolean);
  const hasChildPath = pathSegments.length > 2; // More than just /tenants/:tenant

  // If we're on a tenant route with a child path but only 3 matches (root, authenticated, tenant),
  // it means the child route didn't match and we're showing notFoundComponent
  const isNotFound = isOnTenantRoute && hasChildPath && matchCount === 3;

  // If we're on a 404 page, return empty breadcrumbs
  if (isNotFound) {
    return [];
  }

  const breadcrumbs = generateBreadcrumbs(
    location.pathname,
    cleanParams,
    isControlPlaneEnabled,
  );

  // Update the Home breadcrumb href with the conditional route
  if (breadcrumbs.length > 0 && breadcrumbs[0].label === 'Home' && tenantId) {
    breadcrumbs[0].href = homeRoute.replace(':tenant', tenantId);
  }

  return breadcrumbs;
}
