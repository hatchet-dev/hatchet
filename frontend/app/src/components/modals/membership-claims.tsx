import { ConfirmDialog } from '@/components/v1/molecules/confirm-dialog';
import { Button } from '@/components/v1/ui/button';
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from '@/components/v1/ui/dialog';
import { InlineError } from '@/components/v1/ui/inline-error';
import useControlPlane from '@/hooks/use-control-plane';
import { useCurrentUser } from '@/hooks/use-current-user';
import { canViewPayloadsForMember } from '@/lib/payload-permissions';
import {
  membershipClaimError,
  membershipClaimsQuery,
  respondToMembershipClaim,
} from '@/pages/cloud-enrollment/membership-claims';
import { formatMemberRole } from '@/pages/main/v1/tenant-settings/components/member-primitives';
import { useUserUniverse } from '@/providers/user-universe';
import { appRoutes } from '@/router';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { useState } from 'react';

export function MembershipClaims({ prompt = false }: { prompt?: boolean }) {
  const { currentUser } = useCurrentUser();
  const { isControlPlaneEnabled } = useControlPlane();
  const options = membershipClaimsQuery(isControlPlaneEnabled, currentUser);
  const claims = useQuery(options);
  const queryClient = useQueryClient();
  const { invalidate } = useUserUniverse();
  const navigate = useNavigate();
  const [open, setOpen] = useState(prompt);
  const [declining, setDeclining] = useState<string>();

  const respond = useMutation({
    mutationFn: respondToMembershipClaim,
    onSuccess: async (_, { action, claim }) => {
      if (action === 'accept' || claims.data?.length === 1) {
        setOpen(false);
      }
      if (action === 'accept') {
        await invalidate();
        void navigate({
          to: appRoutes.tenantOverviewRoute.to,
          params: { tenant: claim.tenantId },
        });
      }
    },
    onSettled: () =>
      queryClient.invalidateQueries({ queryKey: options.queryKey }),
  });

  if (!claims.data?.length) {
    return null;
  }

  const decline = claims.data.find((claim) => claim.id === declining);

  return (
    <div className="flex flex-wrap items-center justify-center gap-x-3 gap-y-1 border-b bg-muted/40 px-4 py-2 text-sm">
      Self-hosted tenant access is available.
      <Dialog open={open} onOpenChange={setOpen}>
        <DialogTrigger asChild>
          <Button size="sm" variant="outline">
            Review access
          </Button>
        </DialogTrigger>
        <DialogContent
          className="ph-no-capture ph-no-record sentry-block max-h-[85vh] overflow-y-auto"
          onOpenAutoFocus={(event) => event.preventDefault()}
        >
          <DialogHeader>
            <DialogTitle>Self-hosted tenant access</DialogTitle>
            <DialogDescription>
              Only claim tenants you recognize. Claiming shares your name and
              email (<strong className="break-all">{currentUser?.email}</strong>
              ) with the installation. Your browser sends a tenant sign-in token
              to the listed API.
            </DialogDescription>
          </DialogHeader>
          {claims.data.map((claim) => (
            <section
              key={claim.id}
              aria-labelledby={claim.id}
              className="min-w-0 space-y-2 rounded-md border p-4 text-sm"
            >
              <div id={claim.id} className="break-words font-medium">
                <bdi>{claim.organizationName}</bdi> /{' '}
                <bdi>{claim.tenantName}</bdi>
              </div>
              <div className="break-all font-mono text-xs text-muted-foreground">
                {claim.apiUrl}
              </div>
              <p>
                {formatMemberRole(claim.role)} · Payloads{' '}
                {canViewPayloadsForMember(claim) ? 'visible' : 'hidden'}
              </p>
              {respond.isError && respond.variables.claim.id === claim.id && (
                <InlineError errors={[membershipClaimError(respond.error)]} />
              )}
              <div className="flex flex-wrap justify-end gap-2">
                <Button
                  size="sm"
                  variant="ghost"
                  disabled={respond.isPending}
                  onClick={() => setDeclining(claim.id)}
                >
                  Decline
                </Button>
                <Button
                  size="sm"
                  disabled={respond.isPending}
                  onClick={() => respond.mutate({ claim, action: 'accept' })}
                >
                  {claim.claiming ? 'Retry claim' : 'Claim and open'}
                </Button>
              </div>
            </section>
          ))}
          <DialogFooter>
            <DialogClose asChild>
              <Button size="sm" variant="outline">
                Review later
              </Button>
            </DialogClose>
          </DialogFooter>
        </DialogContent>
      </Dialog>
      {decline && (
        <ConfirmDialog
          isOpen
          title="Decline access"
          description={
            <DialogDescription className="ph-no-capture ph-no-record sentry-block break-words">
              Decline access to{' '}
              <strong>
                {decline.organizationName} / {decline.tenantName}
              </strong>
              ? You will need to ask an owner to add you if you change your
              mind.
            </DialogDescription>
          }
          submitLabel="Decline access"
          isLoading={respond.isPending}
          onSubmit={() => {
            setDeclining(undefined);
            respond.mutate({ claim: decline, action: 'decline' });
          }}
          onCancel={() => setDeclining(undefined)}
        />
      )}
    </div>
  );
}
