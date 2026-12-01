import { queries } from '@/lib/api';
import type { TenantRole } from '@/lib/api/generated/data-contracts';
import { roleAllows } from '@/lib/role-permissions';
import { useAppContext } from '@/providers/app-context';
import { useQuery } from '@tanstack/react-query';

const BUILT_IN_ROLES: TenantRole[] = [
  { name: 'OWNER', label: 'Owner', description: '', operations: [] },
  { name: 'ADMIN', label: 'Admin', description: '', operations: [] },
  { name: 'MEMBER', label: 'Member', description: '', operations: [] },
  { name: 'VIEWER', label: 'Viewer', description: '', operations: [] },
];

// Roles only change when the server is redeployed, so they are fetched once per tenant. The tenant is
// optional because role pickers also render outside tenant routes.
export function useTenantRoles() {
  const { tenantId, membership } = useAppContext();

  const query = useQuery({
    ...queries.roles.list(tenantId ?? ''),
    enabled: !!tenantId,
    staleTime: Infinity,
  });

  // A shard older than the roles endpoint still accepts these, and role pickers would otherwise be empty.
  const roles = query.isError ? BUILT_IN_ROLES : (query.data?.rows ?? []);

  return {
    roles,
    isLoading: query.isLoading,
    // The server enforces every operation, so this only hides controls. A shard older than the roles
    // endpoint answers 404, and failing closed there would lock everyone out of these screens.
    can: (operation: string) =>
      query.isError || roleAllows(roles, membership, operation),
  };
}
