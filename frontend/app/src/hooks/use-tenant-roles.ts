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
    // Without the role definitions (an older shard's 404, or a failed request), fall back to the
    // built-in split, where only admins and owners manage the tenant. The server enforces every
    // operation either way, so this only decides which controls are shown.
    can: (operation: string) =>
      query.isError
        ? membership === 'OWNER' || membership === 'ADMIN'
        : roleAllows(roles, membership, operation),
  };
}
