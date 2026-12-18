import {
  cancelEnrollment,
  checkBrowserAccess,
  getEnrollment,
  reissueEnrollment,
} from './api';
import type { EnrollmentStatus, IssuedToken } from './api';
import { apiOrigin } from './enrollment';
import { Button } from '@/components/v1/ui/button';
import CopyToClipboard from '@/components/v1/ui/copy-to-clipboard';
import { InlineError } from '@/components/v1/ui/inline-error';
import { Input } from '@/components/v1/ui/input';
import { Label } from '@/components/v1/ui/label';
import { Loading } from '@/components/v1/ui/loading';
import type { OrganizationForUser } from '@/lib/api/generated/control-plane/data-contracts';
import { useUserUniverse } from '@/providers/user-universe';
import { appRoutes } from '@/router';
import { useQuery } from '@tanstack/react-query';
import { Link } from '@tanstack/react-router';
import { useEffect, useState } from 'react';

const messages: Record<EnrollmentStatus['status'], string> = {
  waiting: 'Waiting for the installation to contact Cloud.',
  importing:
    'Importing users, tenants and memberships. Let the API finish before changing deployment settings.',
  bound:
    'Bound to Cloud. Waiting for the outbound stream. If this persists, check the API logs and outbound connectivity.',
  connected:
    'Outbound stream connected. Remove HATCHET_CLOUD_ENROLLMENT_TOKEN from the deployment. Future starts use the encrypted credential in the database.',
  expired:
    'The token expired. Reissue it and restart the API using the replacement.',
  cancelled:
    'Setup was cancelled. Remove the bootstrap secret. To start again, open setup from OSS.',
  conflict:
    'Import stopped because identities conflict. Review the OSS API logs, resolve conflicts and restart setup from OSS.',
};

export function EnrollmentProgress({
  organization,
  shard,
  approvedUrl,
  issued,
  onIssued,
  onDiscard,
}: {
  organization: OrganizationForUser;
  shard: string;
  approvedUrl?: string;
  issued?: IssuedToken;
  onIssued: (attempt: {
    organization: string;
    apiUrl: string;
    issued: IssuedToken;
  }) => void;
  onDiscard: () => void;
}) {
  const id = organization.metadata.id;
  const [pending, setPending] = useState(false);
  const [errors, setErrors] = useState<string[]>([]);
  const { data, isError, refetch } = useQuery({
    queryKey: ['shard-enrollment', id, shard],
    queryFn: () => getEnrollment(id, shard),
    refetchInterval: ({ state }) => {
      const status = state.data?.status;
      return status && ['waiting', 'importing', 'bound'].includes(status)
        ? 5000
        : false;
    },
    gcTime: 0,
    retry: false,
  });
  const status = data?.status;
  const origin = data && apiOrigin(data.apiUrl);

  useEffect(() => {
    if (!issued) {
      return;
    }
    if (status && status !== 'waiting' && !pending) {
      onDiscard();
      return;
    }
    const timer = window.setTimeout(
      onDiscard,
      Date.parse(issued.expiresAt) - Date.now(),
    );
    return () => window.clearTimeout(timer);
  }, [issued, onDiscard, status, pending]);

  async function update(action: 'cancel' | 'reissue') {
    if (!origin || pending) {
      return;
    }
    setPending(true);
    setErrors([]);
    try {
      if (action === 'cancel') {
        await cancelEnrollment(id, shard);
        onDiscard();
      } else {
        const replacement = await reissueEnrollment(id, shard);
        onIssued({ organization: id, apiUrl: origin, issued: replacement });
      }
    } catch {
      setErrors([
        `Could not ${action} enrollment. Check owner access and the latest status before retrying.`,
      ]);
    } finally {
      await refetch();
      setPending(false);
    }
  }

  if (isError) {
    return (
      <>
        <InlineError
          errors={[
            'Could not read setup status. Check that you own this organization and the setup link is correct.',
          ]}
        />
        <Button onClick={() => void refetch()}>Retry</Button>
      </>
    );
  }
  if (!data || !status) {
    return <Loading />;
  }
  if (!origin || (approvedUrl && approvedUrl !== origin)) {
    return (
      <InlineError
        errors={[
          'The API address does not match the approved HTTPS origin. Verify the installation with your operator.',
        ]}
      />
    );
  }

  return (
    <>
      <p className="break-all font-mono">{origin}</p>
      <p role="status">{messages[status]}</p>
      {status === 'waiting' && (
        <>
          <p>
            Bookmark this page to resume setup. The token expires{' '}
            {new Date(issued?.expiresAt ?? data.expiresAt).toLocaleString()}.
          </p>
          {issued ? (
            <div className="ph-no-capture ph-no-record sentry-block grid gap-2">
              <Label htmlFor="bootstrap" className="break-all font-mono">
                HATCHET_CLOUD_ENROLLMENT_TOKEN
              </Label>
              <Input
                id="bootstrap"
                className="font-mono"
                readOnly
                autoComplete="off"
                value={issued.token}
                onFocus={(event) => event.target.select()}
              />
              <p className="text-xs text-muted-foreground">
                Shown once. Share only through a secret manager with your
                operator.
              </p>
              <div className="flex items-baseline gap-2">
                <CopyToClipboard text={issued.token} withText />
                <Button variant="ghost" size="sm" onClick={onDiscard}>
                  Hide permanently
                </Button>
              </div>
            </div>
          ) : (
            <p>
              The token cannot be shown again. If you lost it, reissue it to
              invalidate the previous token.
            </p>
          )}
          <p>
            Set{' '}
            <code className="break-all">HATCHET_CLOUD_ENROLLMENT_TOKEN</code> as
            a secret environment variable on the OSS API or Hatchet Lite
            deployment and restart it. Allow outbound HTTPS to cloud.hatchet.run
            and shards.hatchet.run, including long-lived streams. Cloud does not
            need inbound access.
          </p>
        </>
      )}
      {(status === 'waiting' || status === 'expired') && (
        <div className="flex flex-wrap gap-2">
          <Button
            variant="outline"
            disabled={pending}
            onClick={() => void update('reissue')}
          >
            Reissue token
          </Button>
          {status === 'waiting' && (
            <Button
              variant="ghost"
              disabled={pending}
              onClick={() => void update('cancel')}
            >
              Cancel setup
            </Button>
          )}
        </div>
      )}
      <InlineError errors={errors} />
      {status === 'connected' &&
        (data.tenantId ? (
          <BrowserCheck
            key={`${origin}:${data.tenantId}`}
            tenantId={data.tenantId}
            origin={origin}
          />
        ) : (
          <>
            <p>
              Browser access is not verified. Check that you have access to an
              imported tenant, then refresh.
            </p>
            <Button variant="outline" onClick={() => void refetch()}>
              Refresh status
            </Button>
          </>
        ))}
    </>
  );
}

function BrowserCheck({
  tenantId,
  origin,
}: {
  tenantId: string;
  origin: string;
}) {
  const { invalidate } = useUserUniverse();
  const [result, setResult] = useState<
    'idle' | 'checking' | 'error' | 'verified'
  >('idle');

  async function check() {
    setResult('checking');
    try {
      await checkBrowserAccess(tenantId, origin);
      // The tenant may have been imported since the dashboard loaded.
      await invalidate();
      setResult('verified');
    } catch {
      setResult('error');
    }
  }

  if (result === 'verified') {
    return (
      <>
        <p role="status">Browser access and tenant sign-in verified.</p>
        <Button asChild>
          <Link
            to={appRoutes.tenantRunsRoute.to}
            params={{ tenant: tenantId }}
            preload={false}
          >
            Open tenant
          </Link>
        </Button>
      </>
    );
  }
  return (
    <>
      <p>
        Your browser connects directly over your VPC or VPN. Verify that
        <code className="break-all"> {origin} </code>
        is your API before sending a tenant-scoped sign-in token.
      </p>
      {result === 'error' && (
        <InlineError
          errors={[
            'Could not verify tenant access. Check your membership, VPN, private DNS and TLS. Allow https://cloud.hatchet.run and the Authorization and X-Exchange-Token headers in the API’s CORS settings. Confirm the API address matches Cloud.',
          ]}
        />
      )}
      <Button disabled={result === 'checking'} onClick={() => void check()}>
        {result === 'checking' ? 'Checking…' : 'Check browser access'}
      </Button>
    </>
  );
}
