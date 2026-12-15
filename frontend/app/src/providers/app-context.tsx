import { useUserUniverse } from './user-universe';
import useControlPlane from '@/hooks/use-control-plane';
import type { Tenant, User } from '@/lib/api';
import type { OrganizationForUserList } from '@/lib/api/generated/control-plane/data-contracts';
import type { TenantMember } from '@/lib/api/generated/data-contracts';
import { useUserApi } from '@/lib/api/user-wrapper';
import { lastTenantAtom } from '@/lib/atoms';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useParams } from '@tanstack/react-router';
import { useAtom } from 'jotai';
import {
  createContext,
  useContext,
  useMemo,
  useEffect,
  useCallback,
} from 'react';
import type { ReactNode } from 'react';
import invariant from 'tiny-invariant';

/**
 * Shared application context providing user, tenant, and organization data
 *
 * This provider consolidates the previously separate hooks:
 * - useCurrentUser
 * - useTenantDetails
 * - useOrganizations
 *
 * Pattern inspired by PostHogProvider - provides a single source of truth
 * for user, tenant, and organization data across the application.
 */

type UserUniverseData =
  | {
      isUserUniverseLoaded: false;
      membership: undefined;
      organizations: undefined;
    }
  | {
      isUserUniverseLoaded: true;
      isControlPlaneEnabled: true;
      membership: string | undefined;
      organizations: OrganizationForUserList['rows'];
    }
  | {
      isUserUniverseLoaded: true;
      isControlPlaneEnabled: false;
      membership: string | undefined;
      organizations: undefined;
    };

export type AppContextValue = {
  // User data
  user: User | undefined;
  isUserLoading: boolean;
  isUserLoaded: boolean;
  userError: unknown;
  isUserError: boolean;
  invalidateCurrentUser: () => void;

  // Tenant data
  tenant: Tenant | undefined;
  tenantId: string | undefined;
} & UserUniverseData;

export const AppContext = createContext<AppContextValue | null>(null);

interface AppContextProviderProps {
  children: ReactNode;
}

const getTenant = (
  tenantMember: TenantMember | undefined,
): Tenant | undefined => {
  if (!tenantMember) {
    return undefined;
  }

  invariant(tenantMember.tenant);
  return tenantMember.tenant;
};

export function AppContextProvider({ children }: AppContextProviderProps) {
  // Get tenant ID from route params (following TanStack Router best practices)
  // This replaces the old useCurrentTenantId pattern
  const params = useParams({ strict: false });
  const [lastTenant, setLastTenant] = useAtom(lastTenantAtom);
  const tenantParamInPath = params.tenant;
  const organizationParamInPath = params.organization;

  const { isControlPlaneEnabled, isControlPlaneLoading } = useControlPlane();
  // Fetch current user only after we know which API owns the session. Calling
  // the shard while that is unknown treats a control-plane cookie as a new
  // session and replaces it, which drops a pending MFA login.
  const { userGetCurrentQuery } = useUserApi();
  const currentUserQuery = useQuery({
    ...userGetCurrentQuery(),
    enabled: !isControlPlaneLoading,
    retry: false,
  });

  const queryClient = useQueryClient();

  const invalidateCurrentUser = useCallback(() => {
    queryClient.resetQueries({
      queryKey: userGetCurrentQuery().queryKey,
    });
  }, [queryClient, userGetCurrentQuery]);
  const {
    isLoaded: isUserUniverseLoaded,
    organizations,
    tenantMemberships,
  } = useUserUniverse();

  const organizationScopedTenantId = useMemo(() => {
    if (!organizationParamInPath || !isControlPlaneEnabled || !organizations) {
      return undefined;
    }

    const organization = organizations.find(
      (org) => org.metadata.id === organizationParamInPath,
    );

    if (!organization) {
      return undefined;
    }

    const lastTenantBelongsToOrganization = organization.tenants.some(
      (tenant) => tenant.id === lastTenant?.metadata.id,
    );

    if (lastTenantBelongsToOrganization) {
      return lastTenant?.metadata.id;
    }

    return organization.tenants[0]?.id;
  }, [
    organizationParamInPath,
    isControlPlaneEnabled,
    organizations,
    lastTenant?.metadata.id,
  ]);

  const lastTenantMembership = useMemo(() => {
    if (!lastTenant?.metadata.id || !tenantMemberships) {
      return undefined;
    }

    return tenantMemberships.find(
      (membership) => membership.tenant?.metadata.id === lastTenant.metadata.id,
    );
  }, [lastTenant?.metadata.id, tenantMemberships]);

  const fallbackTenantId =
    lastTenantMembership?.tenant?.metadata.id ??
    tenantMemberships?.[0]?.tenant?.metadata.id;

  const potentiallyValidTenantId =
    tenantParamInPath || organizationScopedTenantId || fallbackTenantId;

  const validTenantMembership = useMemo(() => {
    if (!potentiallyValidTenantId || !tenantMemberships) {
      return undefined;
    }

    return tenantMemberships.find(
      (m) => m.tenant?.metadata.id === potentiallyValidTenantId,
    );
  }, [potentiallyValidTenantId, tenantMemberships]);

  const tenant = useMemo(() => {
    return getTenant(validTenantMembership);
  }, [validTenantMembership]);

  // Update last tenant atom when tenant changes
  useEffect(() => {
    if (tenant && tenant.metadata.id !== lastTenant?.metadata.id) {
      setLastTenant(tenant);
    }
  }, [tenant, lastTenant, setLastTenant]);

  const value = useMemo<AppContextValue>(() => {
    const baseValue = {
      // User
      user: currentUserQuery.data,
      isUserLoaded: currentUserQuery.isSuccess,
      isUserLoading: currentUserQuery.isLoading,
      userError: currentUserQuery.error,
      isUserError: currentUserQuery.isError,
      invalidateCurrentUser,

      // Tenant
      tenant,
      tenantId: tenantParamInPath || tenant?.metadata.id,
    };

    if (!isUserUniverseLoaded) {
      return {
        ...baseValue,
        isUserUniverseLoaded: false,
        membership: undefined,
        organizations: undefined,
      };
    }

    if (isControlPlaneEnabled) {
      return {
        ...baseValue,
        isUserUniverseLoaded: true,
        isControlPlaneEnabled: true,
        membership: validTenantMembership?.role,
        organizations: organizations || [],
      };
    }

    return {
      ...baseValue,
      isUserUniverseLoaded: true,
      isControlPlaneEnabled: false,
      membership: validTenantMembership?.role,
      organizations: undefined,
    };
  }, [
    currentUserQuery.data,
    currentUserQuery.isLoading,
    currentUserQuery.isSuccess,
    currentUserQuery.error,
    currentUserQuery.isError,
    invalidateCurrentUser,
    tenant,
    tenantParamInPath,
    isUserUniverseLoaded,
    isControlPlaneEnabled,
    validTenantMembership?.role,
    organizations,
  ]);

  return <AppContext.Provider value={value}>{children}</AppContext.Provider>;
}

/**
 * Hook to access the shared app context
 *
 * Throws an error if used outside of AppContextProvider
 */
export function useAppContext() {
  const context = useContext(AppContext);

  if (!context) {
    throw new Error('useAppContext must be used within AppContextProvider');
  }

  return context;
}

export function useOptionalAppContext() {
  return useContext(AppContext);
}
