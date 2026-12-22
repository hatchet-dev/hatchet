import { MemberEmail, RoleBadge } from '../../components/member-primitives';
import { ConfirmDialog } from '@/components/v1/molecules/confirm-dialog';
import { SimpleTable } from '@/components/v1/molecules/simple-table/simple-table';
import { Button } from '@/components/v1/ui/button';
import { DialogDescription } from '@/components/v1/ui/dialog';
import { InlineError } from '@/components/v1/ui/inline-error';
import { canViewPayloadsForMember } from '@/lib/payload-permissions';
import type { MembershipClaim } from '@/pages/cloud-enrollment/membership-claims';
import {
  membershipClaimError,
  membershipClaimsQuery,
  revokeMembershipClaim,
} from '@/pages/cloud-enrollment/membership-claims';
import { useAppContext } from '@/providers/app-context';
import { useMutation, useQuery } from '@tanstack/react-query';
import { useState } from 'react';

export function PendingClaimsSection({ tenantId }: { tenantId: string }) {
  const context = useAppContext();
  const claims = useQuery(
    membershipClaimsQuery(
      context.isUserUniverseLoaded && context.isControlPlaneEnabled,
      context.user,
      {
        id: tenantId,
        role: context.membership,
        region: context.tenant?.region,
      },
    ),
  );
  const [selected, setSelected] = useState<string>();
  const revoke = useMutation({
    mutationFn: (claimId: string) => revokeMembershipClaim(tenantId, claimId),
    onSuccess: () => setSelected(undefined),
    onSettled: () => claims.refetch(),
  });

  if (claims.isError) {
    return <InlineError errors={['Could not load unclaimed tenant access.']} />;
  }
  if (!claims.data?.length) {
    return null;
  }

  const pending = claims.data.find((claim) => claim.id === selected);
  const columns = [
    {
      columnLabel: 'Email',
      cellRenderer: (claim: MembershipClaim) => (
        <MemberEmail email={claim.email} />
      ),
    },
    {
      columnLabel: 'Role',
      cellRenderer: (claim: MembershipClaim) => <RoleBadge role={claim.role} />,
    },
    {
      columnLabel: 'Payloads',
      cellRenderer: (claim: MembershipClaim) =>
        canViewPayloadsForMember(claim) ? 'Visible' : 'Hidden',
    },
    {
      columnLabel: 'Status',
      cellRenderer: (claim: MembershipClaim) =>
        claim.claiming ? 'Claim in progress' : 'Pending',
    },
    {
      columnLabel: 'Actions',
      cellRenderer: (claim: MembershipClaim) => (
        <Button
          size="sm"
          variant="outline"
          disabled={revoke.isPending}
          onClick={() => {
            revoke.reset();
            setSelected(claim.id);
          }}
        >
          Revoke
        </Button>
      ),
    },
  ];

  return (
    <div className="ph-no-capture ph-no-record sentry-block mt-6 space-y-2">
      <h3 className="text-base font-semibold">Unclaimed access</h3>
      <p className="text-sm text-muted-foreground">
        These members can claim their previous access by signing in to Cloud
        with the same verified email.
      </p>
      <SimpleTable
        columns={columns}
        data={claims.data}
        rowKey={(claim) => claim.id}
      />
      {pending && (
        <ConfirmDialog
          isOpen
          title="Revoke unclaimed access"
          description={
            <div className="ph-no-capture ph-no-record sentry-block space-y-3">
              <DialogDescription>
                Prevent <strong>{pending.email}</strong> from claiming access to
                this tenant?
              </DialogDescription>
              {revoke.isError && (
                <InlineError errors={[membershipClaimError(revoke.error)]} />
              )}
            </div>
          }
          submitLabel="Revoke access"
          isLoading={revoke.isPending}
          onSubmit={() => revoke.mutate(pending.id)}
          onCancel={() => setSelected(undefined)}
        />
      )}
    </div>
  );
}
