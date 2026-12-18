import { createEnrollment } from './api';
import type { IssuedToken } from './api';
import {
  enrollmentSchema,
  fingerprint,
  regions,
  setupDefaults,
} from './enrollment';
import { EnrollmentProgress } from './progress';
import { SetupCard, SetupScreen } from '@/components/layout/setup-card';
import { Button } from '@/components/v1/ui/button';
import { Checkbox } from '@/components/v1/ui/checkbox';
import { InlineError } from '@/components/v1/ui/inline-error';
import { Input } from '@/components/v1/ui/input';
import { Label } from '@/components/v1/ui/label';
import { Loading } from '@/components/v1/ui/loading';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/v1/ui/select';
import useControlPlane from '@/hooks/use-control-plane';
import { getApiErrorStatus } from '@/lib/api/api';
import type { OrganizationForUser } from '@/lib/api/generated/control-plane/data-contracts';
import { useUserUniverse } from '@/providers/user-universe';
import { appRoutes } from '@/router';
import { useQuery } from '@tanstack/react-query';
import { Link, useLocation, useNavigate } from '@tanstack/react-router';
import { useCallback, useState } from 'react';

type Attempt = {
  organization: string;
  apiUrl: string;
  issued: IssuedToken;
};

export default function CloudEnrollment() {
  const { isControlPlaneEnabled } = useControlPlane();
  const { isLoaded, organizations } = useUserUniverse();
  const { publicKey, organization, shard } =
    appRoutes.cloudEnrollmentRoute.useSearch();
  const hash = useLocation({ select: (location) => location.hash });
  const navigate = useNavigate();
  // Only the identifiers survive a reload. The one-time response must not
  // enter router state, the mutation cache, storage or error reporting.
  const [attempt, setAttempt] = useState<{
    organization: string;
    apiUrl: string;
    shard: string;
    issued?: IssuedToken;
  }>();
  const discard = useCallback(() => {
    setAttempt((current) => current && { ...current, issued: undefined });
  }, []);
  const owners = organizations?.filter((org) => org.isOwner) ?? [];
  const owner = owners.find((org) => org.metadata.id === organization);

  function showAttempt(next: Attempt) {
    setAttempt({ ...next, shard: next.issued.shardId });
    void navigate({
      to: appRoutes.cloudEnrollmentRoute.to,
      search: { organization: next.organization, shard: next.issued.shardId },
      replace: true,
    });
  }

  function content() {
    if (!isLoaded) {
      return <Loading />;
    }
    if (!isControlPlaneEnabled || !owners.length || (organization && !owner)) {
      return (
        <InlineError
          errors={[
            'Sign in to Hatchet Cloud as an owner of the destination organization.',
          ]}
        />
      );
    }
    if (owner && shard) {
      const current =
        attempt?.organization === organization && attempt?.shard === shard
          ? attempt
          : undefined;
      return (
        <EnrollmentProgress
          key={`${owner.metadata.id}:${shard}`}
          organization={owner}
          shard={shard}
          issued={current?.issued}
          approvedUrl={current?.apiUrl}
          onIssued={showAttempt}
          onDiscard={discard}
        />
      );
    }
    if (!publicKey || organization || shard) {
      return (
        <InlineError
          errors={[
            'This setup link is incomplete. Open Settings → Connect to Hatchet Cloud on your OSS installation.',
          ]}
        />
      );
    }
    return (
      <Approval
        key={`${publicKey}:${hash}`}
        owners={owners}
        publicKey={publicKey}
        defaults={setupDefaults(hash)}
        onIssued={showAttempt}
      />
    );
  }

  return (
    <SetupScreen
      topRight={
        <Button variant="ghost" size="sm" asChild>
          <Link to={appRoutes.authenticatedRoute.to}>Close</Link>
        </Button>
      }
    >
      <SetupCard
        title="Connect a self-hosted installation"
        description={
          owner && shard
            ? owner.name
            : 'Cloud will manage users and access for the entire installation.'
        }
        className="ph-no-capture ph-no-record sentry-block"
        bodyClassName="space-y-4 text-sm"
      >
        {content()}
      </SetupCard>
    </SetupScreen>
  );
}

function Approval({
  owners,
  publicKey,
  defaults,
  onIssued,
}: {
  owners: OrganizationForUser[];
  publicKey: string;
  defaults: ReturnType<typeof setupDefaults>;
  onIssued: (attempt: Attempt) => void;
}) {
  const [organization, setOrganization] = useState('');
  const [region, setRegion] = useState('');
  const [confirmed, setConfirmed] = useState(false);
  const [pending, setPending] = useState(false);
  const [errors, setErrors] = useState<string[]>([]);
  const key = useQuery({
    queryKey: ['installation-fingerprint', publicKey],
    queryFn: () => fingerprint(publicKey),
    retry: false,
  });
  const selected = owners.find((org) => org.metadata.id === organization);

  async function approve(form: HTMLFormElement) {
    if (pending || !selected || !key.data || !confirmed) {
      return;
    }
    const input = enrollmentSchema.safeParse({
      ...Object.fromEntries(new FormData(form)),
      region,
      publicKey,
    });
    if (!input.success) {
      setErrors(input.error.issues.map((issue) => issue.message));
      return;
    }
    setPending(true);
    try {
      const issued = await createEnrollment(organization, input.data);
      onIssued({ organization, apiUrl: input.data.apiUrl, issued });
    } catch (error) {
      setPending(false);
      setErrors([
        getApiErrorStatus(error) === 409
          ? 'Setup conflicts with an existing installation. Check for an earlier enrollment before trying again.'
          : 'Could not approve setup. Check your owner access, region and endpoint addresses, then try again.',
      ]);
    }
  }

  if (key.isError) {
    return (
      <InlineError
        errors={[
          'Could not verify the installation key. Reopen setup from OSS over HTTPS.',
        ]}
      />
    );
  }

  return (
    <form
      onSubmit={(event) => {
        event.preventDefault();
        void approve(event.currentTarget);
      }}
      className="space-y-4"
    >
      <p>
        Compare this fingerprint with the one in OSS:{' '}
        <code className="select-all">{key.data ?? 'Checking…'}</code>
      </p>
      <fieldset
        disabled={pending}
        className="grid gap-4"
        onChange={() => setConfirmed(false)}
      >
        <div className="grid gap-2">
          <Label htmlFor="organization">Destination organization</Label>
          <Select
            value={organization}
            onValueChange={(value) => {
              setOrganization(value);
              setConfirmed(false);
            }}
          >
            <SelectTrigger id="organization">
              <SelectValue placeholder="Choose an organization you own" />
            </SelectTrigger>
            <SelectContent>
              {owners.map((org) => (
                <SelectItem key={org.metadata.id} value={org.metadata.id}>
                  {org.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <div className="grid gap-2">
          <Label htmlFor="region">Region</Label>
          <Select
            value={region}
            onValueChange={(value) => {
              setRegion(value);
              setConfirmed(false);
            }}
          >
            <SelectTrigger id="region">
              <SelectValue placeholder="Select a region" />
            </SelectTrigger>
            <SelectContent>
              {regions.map((value) => (
                <SelectItem key={value} value={value}>
                  {value}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <div className="grid gap-2">
          <Label htmlFor="shardName">Shard name (optional)</Label>
          <Input id="shardName" name="shardName" />
        </div>
        <div className="grid gap-2">
          <Label htmlFor="apiUrl">Private HTTPS API origin</Label>
          <Input
            id="apiUrl"
            name="apiUrl"
            type="url"
            defaultValue={defaults.apiUrl}
            required
            placeholder="https://api.internal"
          />
          <Label htmlFor="grpcHostPort">gRPC host and port</Label>
          <Input
            id="grpcHostPort"
            name="grpcHostPort"
            defaultValue={defaults.grpcHostPort}
            required
            placeholder="grpc.internal:443"
          />
          <p className="text-xs text-muted-foreground">
            Verify both destinations with your operator. The fingerprint
            identifies the installation key, not these hosts. Clients send
            credentials here.
          </p>
        </div>
      </fieldset>
      <div className="flex items-start gap-2">
        <Checkbox
          id="approval"
          checked={confirmed}
          onCheckedChange={(value) => setConfirmed(value === true)}
          disabled={!selected || !region || !key.data || pending}
        />
        <Label htmlFor="approval" className="leading-5">
          The fingerprint matches and I trust these addresses. I approve moving
          all users, non-internal tenants and memberships to{' '}
          {selected?.name ?? 'this organization'}. Its Cloud owners will have
          owner access to each imported tenant, and their names and emails will
          sync to this installation.
        </Label>
      </div>
      <InlineError errors={errors} />
      <Button type="submit" disabled={pending || !confirmed || !selected}>
        {pending ? 'Approving…' : 'Approve and issue token'}
      </Button>
    </form>
  );
}
