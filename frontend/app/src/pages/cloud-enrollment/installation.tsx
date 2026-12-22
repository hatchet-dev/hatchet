import { getInstallation } from './api';
import { cloudSetupUrl } from './enrollment';
import { CopyButton, DataSharingDetails, OwnerAccess } from './shared';
import { Button } from '@/components/v1/ui/button';
import { InlineError } from '@/components/v1/ui/inline-error';
import { Loading } from '@/components/v1/ui/loading';
import useControlPlane from '@/hooks/use-control-plane';
import { TenantMemberRole } from '@/lib/api';
import { SettingsPageHeader } from '@/pages/main/v1/tenant-settings/components/settings-page-header';
import { useAppContext } from '@/providers/app-context';
import { appRoutes } from '@/router';
import { useQuery } from '@tanstack/react-query';
import {
  ArrowUpRight,
  Cloud,
  Server,
  ShieldCheck,
  Loader2,
  CircleCheck,
} from 'lucide-react';

export default function Installation({
  setupUrl = cloudSetupUrl,
}: {
  setupUrl?: typeof cloudSetupUrl;
}) {
  const { tenant } = appRoutes.tenantRoute.useParams();
  const { membership } = useAppContext();
  const { isSelfHosted, isControlPlaneLoading } = useControlPlane();
  const canConnect =
    isSelfHosted &&
    !isControlPlaneLoading &&
    membership === TenantMemberRole.OWNER;
  const installation = useQuery({
    queryKey: ['cloud-enrollment', tenant],
    queryFn: () => getInstallation(tenant),
    enabled: canConnect,
    retry: false,
    gcTime: 0,
  });

  if (isControlPlaneLoading) {
    return <Loading />;
  }
  if (!canConnect) {
    return (
      <InlineError
        errors={['Only self-hosted tenant owners can start setup.']}
      />
    );
  }
  if (installation.isError) {
    return (
      <div className="space-y-3">
        <InlineError
          errors={[
            'Could not load installation details. Check your owner access and API version.',
          ]}
        />
        <Button variant="outline" onClick={() => void installation.refetch()}>
          Retry
        </Button>
      </div>
    );
  }
  if (!installation.data) {
    return <Loading />;
  }

  const { status, fingerprint, publicKey, apiUrl, grpcHostPort } =
    installation.data;

  const standalone = status === 'standalone';
  const importing = status === 'importing';
  return (
    <div className="mx-auto px-4 py-8 sm:px-6 lg:px-8">
      <SettingsPageHeader
        title={standalone ? 'Connect to Hatchet Cloud' : 'Hatchet Cloud'}
        description={
          standalone
            ? 'Manage access across your entire installation. Use your organization’s SSO when enabled and get telemetry support from Hatchet.'
            : 'Cloud connection for this self-hosted installation.'
        }
      />
      <div className="max-w-3xl space-y-6 text-sm @container">
        {standalone ? (
          <>
            <ConnectionOverview />
            <SetupActions
              link={setupUrl(publicKey, { apiUrl, grpcHostPort })}
            />
            <section className="space-y-3 border-t pt-6">
              <div className="space-y-1">
                <h2 className="text-base font-medium tracking-tight">
                  Installation details
                </h2>
                <p className="text-muted-foreground">
                  Compare the fingerprint with the Cloud owner through a
                  separate channel. Confirm both addresses with your operator.
                </p>
              </div>
              <dl className="divide-y rounded-lg border px-4">
                {[
                  ['Installation fingerprint', fingerprint],
                  ['Private HTTPS API origin', apiUrl],
                  ['gRPC host and port', grpcHostPort],
                ].map(([key, value]) => (
                  <div
                    key={key}
                    className="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1 py-3"
                  >
                    <dt className="text-muted-foreground">{key}</dt>
                    <dd className="min-w-0 select-all break-all font-mono text-xs">
                      {value ?? 'Enter in Cloud'}
                    </dd>
                  </div>
                ))}
              </dl>
            </section>
          </>
        ) : (
          <div
            role="status"
            className="flex items-start gap-3 rounded-lg border bg-muted/20 p-4"
          >
            {importing ? (
              <Loader2
                className="mt-0.5 size-4 shrink-0 motion-safe:animate-spin"
                aria-hidden
              />
            ) : (
              <CircleCheck
                className="mt-0.5 size-4 shrink-0 text-green-600 dark:text-green-400"
                aria-hidden
              />
            )}
            <div className="space-y-1">
              <p className="font-medium">
                {importing
                  ? 'Import is in progress'
                  : 'Cloud now manages sign-in'}
              </p>
              <p className="text-muted-foreground">
                {importing &&
                  'Leave the deployment unchanged while tenants and access are imported. '}
                Follow setup in Hatchet Cloud to check the connection.
              </p>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}

function ConnectionOverview() {
  return (
    <section
      aria-label="What changes when you connect"
      className="divide-y rounded-lg border"
    >
      <div className="grid divide-y @xl:grid-cols-2 @xl:divide-x @xl:divide-y-0">
        <div className="space-y-1.5 p-4 @xl:p-5">
          <h2 className="flex items-center gap-2 font-medium">
            <Cloud
              className="size-4 text-sky-700 dark:text-sky-300"
              aria-hidden
            />
            Managed by Hatchet Cloud
          </h2>
          <p className="text-muted-foreground">
            Sign-in, memberships and roles for all users and every non-internal
            tenant on this installation.
          </p>
        </div>
        <div className="space-y-1.5 p-4 @xl:p-5">
          <h2 className="flex items-center gap-2 font-medium">
            <Server className="size-4 text-muted-foreground" aria-hidden />
            Stays on your infrastructure
          </h2>
          <p className="text-muted-foreground">
            Workflows, workers, run history, logs and payloads. Browsers connect
            directly to your private API.
          </p>
        </div>
      </div>
      <div className="flex items-start gap-2.5 bg-muted/20 p-4 @xl:px-5">
        <ShieldCheck
          className="mt-0.5 size-4 shrink-0 text-muted-foreground"
          aria-hidden
        />
        <div className="space-y-2">
          <OwnerAccess />
          <DataSharingDetails />
        </div>
      </div>
    </section>
  );
}

function SetupActions({ link }: { link: string }) {
  return (
    <section className="space-y-4">
      <div className="space-y-1">
        <h2 className="text-base font-medium tracking-tight">Start setup</h2>
        <p className="text-muted-foreground">
          Review the connection in Cloud or send the link to an organization
          owner. Import starts after approval, when your operator restarts the
          API or Hatchet Lite with a temporary token.
        </p>
      </div>
      <div className="space-y-2.5">
        <div className="flex flex-col gap-2 @sm:flex-row @sm:items-center">
          <Button asChild size="sm">
            <a href={link} target="_blank" rel="noopener noreferrer">
              Continue to Hatchet Cloud
              <ArrowUpRight className="ml-1.5 size-4" aria-hidden />
            </a>
          </Button>
          <CopyButton label="Copy setup link" text={link} />
        </div>
        <p className="text-xs text-muted-foreground">
          Share the link only with the organization owner. It includes the
          public key and any addresses listed below.
        </p>
      </div>
    </section>
  );
}
