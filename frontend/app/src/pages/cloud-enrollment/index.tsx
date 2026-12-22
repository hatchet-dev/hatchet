import { createEnrollment } from './api';
import type { IssuedToken } from './api';
import {
  enrollmentSchema,
  fingerprint,
  maxShardNameLength,
  setupDefaults,
} from './enrollment';
import { EnrollmentProgress } from './progress';
import { AccessSummary, EnrollmentCard, EnrollmentDisabled } from './shared';
import { SetupScreen } from '@/components/layout/setup-card';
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
import { useOrganizationEntitlements } from '@/hooks/use-organization-entitlements';
import type { OrganizationForUser } from '@/lib/api/generated/control-plane/data-contracts';
import { useUserUniverse } from '@/providers/user-universe';
import { appRoutes } from '@/router';
import { useQuery } from '@tanstack/react-query';
import { Link, useLocation, useNavigate } from '@tanstack/react-router';
import { isAxiosError } from 'axios';
import { useCallback, useState } from 'react';

type Attempt = {
  organization: string;
  apiUrl: string;
  shardName: string;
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
    apiUrl?: string;
    shardName?: string;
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
        <EnrollmentCard title="Organization owner access required">
          Sign in to Hatchet Cloud with an account that owns the destination
          organization, or ask an owner to open the original setup link.
        </EnrollmentCard>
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
          shardName={current?.shardName}
          onReissue={(issued) =>
            setAttempt({
              organization: owner.metadata.id,
              shard,
              issued,
              apiUrl: current?.apiUrl,
              shardName: current?.shardName,
            })
          }
          onDiscard={discard}
        />
      );
    }
    if (!publicKey || organization || shard) {
      return (
        <EnrollmentCard title="This setup link is incomplete">
          Open Settings → Connect to Hatchet Cloud on your self-hosted
          installation to get a new link.
        </EnrollmentCard>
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
      {content()}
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
  const [shardName, setShardName] = useState('');
  const [nameTaken, setNameTaken] = useState(false);
  const [confirmed, setConfirmed] = useState(false);
  const [pending, setPending] = useState(false);
  const [errors, setErrors] = useState<string[]>([]);
  const key = useQuery({
    queryKey: ['installation-fingerprint', publicKey],
    queryFn: () => fingerprint(publicKey),
    retry: false,
  });
  const selected = owners.find((org) => org.metadata.id === organization);
  const { entitlements, isFetched } = useOrganizationEntitlements(organization);
  const canEnroll = entitlements?.selfHostedEnrollment === true;

  function resetApproval() {
    setConfirmed(false);
    setNameTaken(false);
    if (errors.length) {
      setErrors([]);
    }
  }

  async function approve(form: HTMLFormElement) {
    if (pending || !selected || !canEnroll || !key.data || !confirmed) {
      return;
    }
    const input = enrollmentSchema.safeParse({
      ...Object.fromEntries(new FormData(form)),
      publicKey,
    });
    if (!input.success) {
      setErrors(input.error.issues.map((issue) => issue.message));
      return;
    }
    setPending(true);
    try {
      const issued = await createEnrollment(organization, input.data);
      onIssued({
        organization,
        apiUrl: input.data.apiUrl,
        shardName: input.data.shardName,
        issued,
      });
    } catch (error) {
      setPending(false);
      if (
        isAxiosError<{ description?: string }>(error) &&
        error.response?.status === 409
      ) {
        setConfirmed(false);
        const description = error.response.data?.description;
        if (
          description === 'shard name is already in use in this organization'
        ) {
          setNameTaken(true);
          return;
        }
        setErrors([
          description === 'API or gRPC address is already registered'
            ? 'The API or gRPC address is already registered. Ask your operator to check for an existing connection before continuing.'
            : 'Registration conflict. Check for an existing setup before trying again.',
        ]);
        return;
      }
      setErrors([
        'Could not approve setup. Check your owner access and endpoint addresses, then try again.',
      ]);
    }
  }

  if (key.isError) {
    return (
      <EnrollmentCard title="Couldn’t verify the installation key">
        Reopen setup from your self-hosted dashboard over HTTPS.
      </EnrollmentCard>
    );
  }

  return (
    <EnrollmentCard
      title="Review installation access"
      description="Approval creates a one-time token. Import starts when your operator uses it."
      footer={
        <Button
          size="sm"
          form="approve-installation"
          type="submit"
          disabled={
            pending || !confirmed || !selected || !canEnroll || nameTaken
          }
        >
          {pending ? 'Approving…' : 'Approve and create token'}
        </Button>
      }
    >
      <form
        id="approve-installation"
        onSubmit={(event) => {
          event.preventDefault();
          void approve(event.currentTarget);
        }}
        className="space-y-4"
      >
        <fieldset
          disabled={pending}
          className="grid items-start gap-4 sm:grid-cols-2"
          onChange={resetApproval}
        >
          <div className="grid gap-2">
            <Label htmlFor="organization">Destination organization</Label>
            <Select
              value={organization}
              onValueChange={(value) => {
                setOrganization(value);
                resetApproval();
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
            {selected &&
              isFetched &&
              !canEnroll &&
              (entitlements ? (
                <EnrollmentDisabled />
              ) : (
                <p role="alert">
                  Couldn’t check enrollment access. Refresh to try again.
                </p>
              ))}
          </div>
          <div className="grid gap-2">
            <Label htmlFor="shardName">Shard name</Label>
            <Input
              id="shardName"
              name="shardName"
              value={shardName}
              onChange={(event) => setShardName(event.target.value)}
              required
              maxLength={maxShardNameLength}
              aria-invalid={nameTaken}
              aria-describedby="shard-hint"
              placeholder="production"
            />
            <p
              id="shard-hint"
              className={
                nameTaken
                  ? 'text-xs text-destructive'
                  : 'text-xs text-muted-foreground break-all'
              }
            >
              {nameTaken ? (
                <span role="alert">
                  That shard name is already in use. Choose another name.
                </span>
              ) : shardName.trim() ? (
                'Self-hosted / ' + shardName.trim()
              ) : (
                'A unique name in this organization'
              )}
            </p>
          </div>
          <div className="grid gap-2 border-t pt-4 sm:col-span-2">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="font-medium">Installation fingerprint</span>
              <code className="select-all rounded bg-muted px-2 py-1 text-xs">
                {key.data ?? 'Checking…'}
              </code>
            </div>
            <p className="text-xs text-muted-foreground mb-2">
              Compare this with the fingerprint in self-hosted Settings. It
              verifies the installation key only.
            </p>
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
              Each address must be unique across Hatchet Cloud. Verify both with
              your operator and confirm gRPC uses TLS. This browser will send a
              tenant sign-in token to the HTTPS API to check access.
            </p>
          </div>
        </fieldset>
        <div className="border-t pt-4">
          <AccessSummary organization={selected?.name} />
          <p className="mt-2 text-muted-foreground">
            Workflows and run data stay on your infrastructure.
          </p>
        </div>
        <div className="flex items-start gap-2">
          <Checkbox
            id="approval"
            checked={confirmed}
            onCheckedChange={(value) => setConfirmed(value === true)}
            disabled={
              !selected ||
              !canEnroll ||
              !shardName.trim() ||
              !key.data ||
              pending ||
              nameTaken
            }
          />
          <Label htmlFor="approval" className="leading-5">
            I verified the fingerprint and both addresses.
          </Label>
        </div>
        <InlineError errors={errors} />
      </form>
    </EnrollmentCard>
  );
}
