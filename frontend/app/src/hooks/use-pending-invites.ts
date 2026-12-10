import useControlPlane from '@/hooks/use-control-plane';
import type { TenantInvite } from '@/lib/api';
import api from '@/lib/api';
import { controlPlaneApi } from '@/lib/api/api';
import type { OrganizationInvite } from '@/lib/api/generated/control-plane/data-contracts';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useCallback } from 'react';

export const pendingInvitesQuery = (isControlPlaneEnabled: boolean) => ({
  queryKey: ['pending-invites', isControlPlaneEnabled],
  queryFn: async () => {
    const [tenantInvitesRes, orgInvitesRes] = await Promise.allSettled([
      isControlPlaneEnabled
        ? controlPlaneApi.userListTenantInvites()
        : api.userListTenantInvites(),
      isControlPlaneEnabled
        ? controlPlaneApi.userListOrganizationInvites()
        : Promise.resolve({ data: { rows: [] } }),
    ]);

    const tenantInvites: TenantInvite[] =
      tenantInvitesRes.status === 'fulfilled'
        ? tenantInvitesRes.value.data.rows || []
        : [];
    const organizationInvites: OrganizationInvite[] =
      orgInvitesRes.status === 'fulfilled'
        ? orgInvitesRes.value.data.rows || []
        : [];

    const tenantCount = tenantInvites.length;
    const orgCount = organizationInvites.length;

    return {
      inviteCount: tenantCount + orgCount,
      tenantInvites,
      organizationInvites,
    };
  },
  refetchInterval: 30_000,
  staleTime: 30_000,
});

export const usePendingInvites = () => {
  const { isControlPlaneEnabled, isControlPlaneLoading } = useControlPlane();
  const queryClient = useQueryClient();

  const query = useQuery({
    ...pendingInvitesQuery(isControlPlaneEnabled),
    enabled: !isControlPlaneLoading,
  });

  const invalidate = useCallback(() => {
    queryClient.invalidateQueries({
      queryKey: ['pending-invites'],
    });
  }, [queryClient]);

  const get = useCallback(
    () =>
      query
        .refetch({
          cancelRefetch: false,
        })
        .then((result) => {
          if (result.isSuccess) {
            return result.data;
          }

          throw result.error ?? new Error('Refetch returned no data');
        }),
    [query],
  );

  return {
    pendingInvitesQuery: query,
    isLoading: isControlPlaneLoading || query.isLoading,
    isLoaded: query.isSuccess,
    invalidate,
    get,
  };
};
