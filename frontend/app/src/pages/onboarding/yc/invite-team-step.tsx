import { SetupCard, SetupScreen } from '@/components/layout/setup-card';
import { Alert, AlertDescription } from '@/components/v1/ui/alert';
import { Button } from '@/components/v1/ui/button';
import { Input } from '@/components/v1/ui/input';
import { Label } from '@/components/v1/ui/label';
import { Spinner } from '@/components/v1/ui/loading';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/v1/ui/select';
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

// What a teammate gets in the organization's tenants. Member by default, the
// same default the organization's own invite form uses: this step also runs
// for organizations whose tenants are already carrying production work.
const TENANT_ROLES = [
  { value: OrganizationInviteTenantRole.MEMBER, label: 'Member' },
  { value: OrganizationInviteTenantRole.ADMIN, label: 'Admin' },
  { value: OrganizationInviteTenantRole.VIEWER, label: 'Viewer' },
] as const;

// The API accepts at most 100 tenant grants per invite.
const MAX_INVITE_GRANTS = 100;

type InviteResult = {
  email: string;
  error?: string;
};

// The last step of the YC onboarding: invite the team into the organization the
// deal was applied to. Invitees join the organization as members, and the
// access they get in its tenants is chosen here rather than assumed.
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
  const [tenantRole, setTenantRole] = useState<OrganizationInviteTenantRole>(
    OrganizationInviteTenantRole.MEMBER,
  );
  // Addresses already invited, which a retry must not send again.
  const [invited, setInvited] = useState<ReadonlySet<string>>(new Set());

  const organization = organizations?.find(
    (org) => org.metadata.id === organizationId,
  );

  const activeTenants = useMemo(
    () =>
      (organization?.tenants ?? [])
        .filter((tenant) => tenant.status === TenantStatusType.ACTIVE)
        .slice(0, MAX_INVITE_GRANTS),
    [organization],
  );

  const tenants = useMemo(
    () =>
      activeTenants.map((tenant) => ({
        tenantId: tenant.id,
        tenantRole,
      })),
    [activeTenants, tenantRole],
  );

  const invite = useMutation({
    ...orgApi.organizationInviteCreateMutation(organizationId),
  });

  const send = useMutation({
    mutationFn: async () => {
      const addresses = addressesToSend(emails, invited);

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
      setInvited((previous) => {
        const next = new Set(previous);
        for (const result of sent) {
          if (!result.error) {
            next.add(result.email);
          }
        }

        return next;
      });

      // The organization's invite list and seat usage both changed.
      await queryClient.invalidateQueries({
        predicate: (query) =>
          typeof query.queryKey[0] === 'string' &&
          query.queryKey[0].startsWith('organization-invite'),
      });
    },
  });

  const addresses = addressesToSend(emails, invited);
  const pendingCount = addresses.length;
  const tenantSummary =
    activeTenants.length === 1
      ? `tenant ${activeTenants[0].name}`
      : `${activeTenants.length} tenants`;
  // A rough shape check only: the server validates the address, and this is
  // just to keep an obvious typo from being sent.
  const allAddressesLookValid = addresses.every((email) =>
    /^[^@\s]+@[^@\s]+\.[^@\s]+$/.test(email),
  );
  const failed = results.filter((result) => result.error);
  const succeeded = results.filter((result) => !result.error);

  // The universe is what resolves the organization and its tenants, so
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
    const invitedCount = invited.size;

    return (
      <SetupScreen>
        <SetupCard
          title="You're all set"
          description={`${creditsApplied ? `${creditsApplied} in credits is` : `${dealTitle} is`} active on ${organization?.name ?? 'your organization'}, and ${invitedCount === 1 ? 'one invite is' : `${invitedCount} invites are`} on the way.`}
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
                disabled={invited.has(email.trim())}
                onChange={(event) => {
                  const next = [...emails];
                  next[index] = event.target.value;
                  setEmails(next);
                }}
              />
              {invited.has(email.trim()) ? (
                <p className="text-xs text-muted-foreground">Invited</p>
              ) : null}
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

          <div className="flex flex-col gap-2 border-t border-border pt-3">
            <Label htmlFor="yc-invite-tenant-role" className="text-sm">
              Access in {tenantSummary}
            </Label>
            <Select
              value={tenantRole}
              onValueChange={(value) => {
                const role = TENANT_ROLES.find(
                  (option) => option.value === value,
                );

                if (role) {
                  setTenantRole(role.value);
                }
              }}
              disabled={send.isPending}
            >
              <SelectTrigger id="yc-invite-tenant-role" className="h-8 w-40">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {TENANT_ROLES.map((option) => (
                  <SelectItem key={option.value} value={option.value}>
                    {option.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <p className="text-xs text-muted-foreground">
              Everyone invited here joins the organization as a member. You can
              change tenant access, or invite with different access, from
              organization settings.
            </p>
          </div>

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

// The control plane answers invite failures with {errors: [{description}]},
// and some failures carry a top-level description instead. The body is parsed
// rather than trusted: a proxy or an unexpected failure can put anything
// there.
const inviteErrorSchema = z.object({
  description: z.string().optional(),
  errors: z.array(z.object({ description: z.string().optional() })).optional(),
});

export function inviteErrorMessage(error: unknown): string {
  const fallback = 'could not be invited';

  if (!isAxiosError(error)) {
    return fallback;
  }

  const parsed = inviteErrorSchema.safeParse(error.response?.data);
  if (!parsed.success) {
    return fallback;
  }

  return (
    parsed.data.errors?.[0]?.description ?? parsed.data.description ?? fallback
  );
}

// Addresses a submit should send: the ones typed in, minus the ones already
// invited. Re-sending a successful address makes the API reject it as already
// pending, so a retry for one failed teammate would report the others as
// failures too.
export function addressesToSend(
  emails: readonly string[],
  alreadyInvited: ReadonlySet<string>,
): string[] {
  const seen = new Set<string>();

  return emails
    .map((email) => email.trim())
    .filter((email) => {
      if (email.length === 0 || alreadyInvited.has(email) || seen.has(email)) {
        return false;
      }

      seen.add(email);

      return true;
    });
}
