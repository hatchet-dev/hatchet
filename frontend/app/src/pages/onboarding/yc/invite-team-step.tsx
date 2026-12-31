import { SetupCard, SetupScreen } from '@/components/layout/setup-card';
import { Alert, AlertDescription } from '@/components/v1/ui/alert';
import { Button } from '@/components/v1/ui/button';
import { Input } from '@/components/v1/ui/input';
import { Label } from '@/components/v1/ui/label';
import { Spinner } from '@/components/v1/ui/loading';
import {
  OrganizationInviteTenantRole,
  OrganizationMemberRoleType,
  TenantStatusType,
} from '@/lib/api/generated/control-plane/data-contracts';
import { useOrganizationApi } from '@/lib/api/organization-wrapper';
import { useUserUniverse } from '@/providers/user-universe';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { isAxiosError } from 'axios';
import { useMemo, useState } from 'react';
import { z } from 'zod';

const INITIAL_ROWS = 3;

// The API accepts at most 100 workspace grants per invite.
const MAX_INVITE_GRANTS = 100;

type InviteResult = {
  email: string;
  error?: string;
};

// The last step of the YC onboarding: invite the team into the organization the
// deal was applied to. Invitees join as members with admin access to the
// organization's workspaces, which is what a founder's first teammates need.
export function InviteTeamStep({
  organizationId,
  dealTitle,
  creditsApplied,
  onFinish,
}: {
  organizationId: string;
  dealTitle: string;
  // The credit the deal granted, already formatted, when there is one.
  creditsApplied?: string;
  onFinish: () => void;
}) {
  const orgApi = useOrganizationApi();
  const queryClient = useQueryClient();
  const { organizations, isLoaded: isUniverseLoaded } = useUserUniverse();
  const [emails, setEmails] = useState<string[]>(
    Array.from({ length: INITIAL_ROWS }, () => ''),
  );
  const [results, setResults] = useState<InviteResult[]>([]);

  const organization = organizations?.find(
    (org) => org.metadata.id === organizationId,
  );

  const tenants = useMemo(
    () =>
      (organization?.tenants ?? [])
        .filter((tenant) => tenant.status === TenantStatusType.ACTIVE)
        .slice(0, MAX_INVITE_GRANTS)
        .map((tenant) => ({
          tenantId: tenant.id,
          tenantRole: OrganizationInviteTenantRole.ADMIN,
        })),
    [organization],
  );

  const invite = useMutation({
    ...orgApi.organizationInviteCreateMutation(organizationId),
  });

  const send = useMutation({
    mutationFn: async () => {
      const addresses = emails
        .map((email) => email.trim())
        .filter((email) => email.length > 0);

      const sent: InviteResult[] = [];

      // One request per address, sequentially: a rejected address (already a
      // member, or over the seat limit) must not hide the ones that worked.
      for (const email of addresses) {
        try {
          await invite.mutateAsync({
            inviteeEmail: email,
            role: OrganizationMemberRoleType.MEMBER,
            tenants,
          });
          sent.push({ email });
        } catch (error) {
          sent.push({
            email,
            error: inviteErrorMessage(error),
          });
        }
      }

      return sent;
    },
    onSuccess: async (sent) => {
      setResults(sent);

      // The organization's invite list and seat usage both changed.
      await queryClient.invalidateQueries({
        predicate: (query) =>
          typeof query.queryKey[0] === 'string' &&
          query.queryKey[0].startsWith('organization-invite'),
      });
    },
  });

  const addresses = emails
    .map((email) => email.trim())
    .filter((email) => email.length > 0);
  const pendingCount = addresses.length;
  // A rough shape check only: the server validates the address, and this is
  // just to keep an obvious typo from being sent.
  const allAddressesLookValid = addresses.every((email) =>
    /^[^@\s]+@[^@\s]+\.[^@\s]+$/.test(email),
  );
  const failed = results.filter((result) => result.error);
  const succeeded = results.filter((result) => !result.error);

  // The universe is what resolves the organization and its workspaces, so
  // nothing interactive renders until it has loaded.
  if (!isUniverseLoaded) {
    return (
      <SetupScreen>
        <SetupCard title="Finishing up" description="One moment.">
          <div className="flex justify-center py-4">
            <Spinner />
          </div>
        </SetupCard>
      </SetupScreen>
    );
  }

  // The deal was applied to an organization this account cannot see, which
  // happens when it was applied from a different account.
  if (!organization) {
    return (
      <SetupScreen>
        <SetupCard
          title={`${dealTitle} is applied`}
          description="The deal is active on an organization this account is not a member of. Sign in with the account that applied it to invite your team."
          footer={<Button onClick={onFinish}>Go to Hatchet</Button>}
        >
          <Alert>
            <AlertDescription>
              Nothing else is needed for the deal itself: it is already on that
              organization's billing.
            </AlertDescription>
          </Alert>
        </SetupCard>
      </SetupScreen>
    );
  }

  if (results.length > 0 && failed.length === 0) {
    return (
      <SetupScreen>
        <SetupCard
          title="You're all set"
          description={`${creditsApplied ? `${creditsApplied} in credits is` : `${dealTitle} is`} active on ${organization?.name ?? 'your organization'}, and ${succeeded.length === 1 ? 'one invite is' : `${succeeded.length} invites are`} on the way.`}
          footer={<Button onClick={onFinish}>Go to Hatchet</Button>}
        >
          <Alert>
            <AlertDescription>
              {creditsApplied
                ? `${creditsApplied} sits on this organization's billing and is drawn down before you are charged. `
                : 'Your YC credits sit on this organization’s billing. '}
              You can invite more teammates any time from organization settings.
            </AlertDescription>
          </Alert>
        </SetupCard>
      </SetupScreen>
    );
  }

  return (
    <SetupScreen>
      <SetupCard
        title="Invite your team"
        description={`${creditsApplied ? `${creditsApplied} in credits is` : `${dealTitle} is`} active on ${organization?.name ?? 'your organization'}. Invite the teammates who will build on Hatchet with you.`}
        footer={
          <>
            <Button variant="ghost" onClick={onFinish}>
              {results.length > 0 ? 'Continue anyway' : 'Skip for now'}
            </Button>
            <Button
              onClick={() => send.mutate()}
              disabled={
                send.isPending ||
                pendingCount === 0 ||
                !allAddressesLookValid ||
                tenants.length === 0
              }
            >
              {send.isPending
                ? 'Sending…'
                : `Send ${pendingCount === 1 ? 'invite' : 'invites'}`}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3">
          {emails.map((email, index) => (
            // The rows are a list the user types into: there is no id to key
            // on, and they are never reordered.
            <div key={index} className="flex flex-col gap-1">
              <Label htmlFor={`yc-invite-${index}`} className="sr-only">
                Teammate email
              </Label>
              <Input
                id={`yc-invite-${index}`}
                type="email"
                autoComplete="off"
                placeholder="teammate@yourcompany.com"
                value={email}
                onChange={(event) => {
                  const next = [...emails];
                  next[index] = event.target.value;
                  setEmails(next);
                }}
              />
            </div>
          ))}

          <Button
            variant="ghost"
            size="sm"
            className="self-start"
            onClick={() => setEmails([...emails, ''])}
          >
            Add another
          </Button>

          {failed.length > 0 ? (
            <Alert variant="destructive">
              <AlertDescription>
                <div className="flex flex-col gap-1">
                  {failed.map((result) => (
                    <div key={result.email}>
                      {result.email}: {result.error}
                    </div>
                  ))}
                </div>
              </AlertDescription>
            </Alert>
          ) : null}

          {succeeded.length > 0 && failed.length > 0 ? (
            <div className="text-sm text-muted-foreground">
              Invited {succeeded.map((result) => result.email).join(', ')}.
            </div>
          ) : null}
        </div>
      </SetupCard>
    </SetupScreen>
  );
}

// The control plane answers invite failures with {errors: [{description}]}.
// The body is parsed rather than trusted: a proxy or an unexpected failure can
// put anything there.
const inviteErrorSchema = z.object({
  errors: z.array(z.object({ description: z.string().optional() })).optional(),
});

function inviteErrorMessage(error: unknown): string {
  const fallback = 'could not be invited';

  if (!isAxiosError(error)) {
    return fallback;
  }

  const parsed = inviteErrorSchema.safeParse(error.response?.data);
  if (!parsed.success) {
    return fallback;
  }

  return parsed.data.errors?.[0]?.description ?? fallback;
}
