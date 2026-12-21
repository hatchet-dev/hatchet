import { SideNav } from '../../../components/v1/nav/side-nav';
import { sideNavItems } from './side-nav-items';
import { MainContent } from '@/components/layout/main-content';
import { ThreeColumnLayout } from '@/components/layout/three-column-layout';
import { SidePanel } from '@/components/v1/nav/side-panel';
import { Loading } from '@/components/v1/ui/loading';
import useControlPlane from '@/hooks/use-control-plane';
import { useOrganizations } from '@/hooks/use-organizations';
import { useTenantDetails } from '@/hooks/use-tenant';
import { useTenantEntitlements } from '@/hooks/use-tenant-entitlements';
import { queries } from '@/lib/api';
import type { MembershipsContextType, UserContextType } from '@/lib/outlet';
import { useContextFromParent } from '@/lib/outlet';
import { OutletWithContext, useOutletContext } from '@/lib/router-helpers';
import { useQueryClient } from '@tanstack/react-query';
import { useMatches } from '@tanstack/react-router';
import type { ReactNode } from 'react';
import { useEffect, useMemo } from 'react';

export function MainShell({ children }: { children?: ReactNode }) {
  const ctx = useOutletContext<UserContextType & MembershipsContextType>();
  const { user, memberships } = ctx;
  const { tenantId, isUserUniverseLoaded } = useTenantDetails();
  const { isControlPlaneEnabled, canBill } = useControlPlane();
  const { getOrganizationIdForTenant } = useOrganizations();
  const queryClient = useQueryClient();
  const orgId = isControlPlaneEnabled
    ? tenantId
      ? (getOrganizationIdForTenant(tenantId) ?? undefined)
      : undefined
    : undefined;

  useEffect(() => {
    if (!tenantId) {
      return;
    }

    void queryClient.prefetchQuery(
      queries.workflows.list(tenantId, { limit: 200 }),
    );
  }, [queryClient, tenantId]);

  const { entitlements } = useTenantEntitlements();
  const hasDurableStreams = !!entitlements?.durableStreams;
  const hasServerlessEndpoints = !!entitlements?.serverlessOperator;
  const hasSandboxProviders = !!entitlements?.sandboxOperator;

  const navSections = useMemo(
    () =>
      sideNavItems({
        canBill,
        isControlPlaneEnabled,
        orgId,
        hasServerlessEndpoints,
        hasSandboxProviders,
        hasDurableStreams,
      }),
    [
      canBill,
      isControlPlaneEnabled,
      orgId,
      hasServerlessEndpoints,
      hasSandboxProviders,
      hasDurableStreams,
    ],
  );

  const contentPadding = useMatches({
    select: (matches) =>
      matches.some((m) => m.staticData.contentPadding === 'none')
        ? 'none'
        : undefined,
  });

  const childCtx = useContextFromParent({
    user,
    memberships,
  });
  const content = !isUserUniverseLoaded ? (
    <Loading className="items-center justify-center" />
  ) : (
    (children ?? <OutletWithContext context={childCtx} />)
  );

  return (
    <ThreeColumnLayout
      sidebar={<SideNav navItems={navSections} />}
      sidePanel={<SidePanel />}
      // mainClassName="overflow-auto"
      mainContainerType="inline-size"
    >
      <MainContent contentPadding={contentPadding}>{content}</MainContent>
    </ThreeColumnLayout>
  );
}

function Main() {
  return <MainShell />;
}

export default Main;
