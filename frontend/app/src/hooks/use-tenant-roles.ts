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
// optional because role pickers also render outside tenant routes. Pages outside a tenant route, such
// as the CLI login approval, pass the tenant and role they act on instead of the current ones.
export function useTenantRoles(target?: {
  tenantId: string | undefined;
  membership: string | undefined;
}) {
  const appContext = useAppContext();
  const { tenantId, membership } = target ?? appContext;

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
