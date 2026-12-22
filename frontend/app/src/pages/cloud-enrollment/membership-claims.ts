import { enrollmentSchema } from './enrollment';
import { controlPlaneApi } from '@/lib/api/api';
import { TenantMemberRole } from '@/lib/api/generated/data-contracts';
import type { User } from '@/lib/api/generated/data-contracts';
import { isAxiosError } from 'axios';
import { z } from 'zod';

const claimSchema = z.object({
  id: z.string().uuid(),
  tenantId: z.string().uuid(),
  tenantName: z.string(),
  organizationName: z.string(),
  apiUrl: enrollmentSchema.shape.apiUrl,
  email: z.string(),
  role: z.nativeEnum(TenantMemberRole),
  canViewPayloads: z.boolean(),
  claiming: z.boolean(),
});

export type MembershipClaim = z.infer<typeof claimSchema>;

const userClaimsPath = '/api/v1/control-plane/users/membership-claims';
const tenantClaimsPath = (tenantId: string) =>
  `/api/v1/control-plane/tenants/${tenantId}/membership-claims`;

export function membershipClaimsQuery(
  cloud: boolean,
  user: Pick<User, 'metadata' | 'emailVerified'> | undefined,
  tenant?: { id: string; role: string | undefined; region?: string },
) {
  const enabled =
    cloud &&
    !!user?.emailVerified &&
    (!tenant ||
      (tenant.role === TenantMemberRole.OWNER &&
        tenant.region?.split(':')[0] === 'self-hosted'));
  return {
    queryKey: [
      'membership-claims',
      enabled ? user?.metadata.id : null,
      tenant?.id,
    ],
    enabled,
    queryFn: async () => {
      const { data } = await controlPlaneApi.instance.get<unknown>(
        tenant ? tenantClaimsPath(tenant.id) : userClaimsPath,
      );
      return z.object({ rows: z.array(claimSchema) }).parse(data).rows;
    },
    retry: false,
    staleTime: 30_000,
    refetchOnWindowFocus: true,
    // Only owners watching a tenant's Members page need live status.
    ...(tenant && { refetchInterval: 30_000 }),
  };
}

export async function respondToMembershipClaim({
  claim,
  action,
}: {
  claim: MembershipClaim;
  action: 'accept' | 'decline';
}) {
  await controlPlaneApi.instance.post(
    `${userClaimsPath}/${claim.id}/${action}`,
  );
}

export async function revokeMembershipClaim(tenantId: string, claimId: string) {
  await controlPlaneApi.instance.delete(
    `${tenantClaimsPath(tenantId)}/${claimId}`,
  );
}

export function membershipClaimError(error: unknown) {
  switch (isAxiosError(error) && error.response?.status) {
    case 403:
      return 'Ask the organization owner to check your permissions and available seats.';
    case 404:
      return 'This access is no longer available.';
    case 409:
      return 'The installation rejected this claim. Try again or contact its operator.';
    case 503:
      return 'The installation may be offline or still syncing. Try again shortly.';
    default:
      return 'Could not update access. Try again.';
  }
}
