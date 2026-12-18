import { getInstallation } from './api';
import { cloudSetupUrl } from './enrollment';
import { Button } from '@/components/v1/ui/button';
import { InlineError } from '@/components/v1/ui/inline-error';
import { Loading } from '@/components/v1/ui/loading';
import useControlPlane from '@/hooks/use-control-plane';
import { TenantMemberRole } from '@/lib/api';
import { SettingsPageHeader } from '@/pages/main/v1/tenant-settings/components/settings-page-header';
import { useAppContext } from '@/providers/app-context';
import { appRoutes } from '@/router';
import { useQuery } from '@tanstack/react-query';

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

  if (!canConnect) {
    return (
      <InlineError
        errors={['Only self-hosted tenant owners can start setup.']}
      />
    );
  }
  if (installation.isError) {
    return (
      <InlineError
        errors={[
          'Could not load the installation key. Check owner access and the OSS API version, then reload.',
        ]}
      />
    );
  }
  if (!installation.data) {
    return <Loading />;
  }

  const { status, fingerprint, publicKey, apiUrl, grpcHostPort } =
    installation.data;
  return (
    <div className="mx-auto px-4 py-8 sm:px-6 lg:px-8">
      <SettingsPageHeader
        title="Connect to Hatchet Cloud"
        description="This moves all users, non-internal tenants and memberships on this installation under one Cloud organization, not just this tenant."
      />
      <div className="max-w-xl space-y-4 text-sm">
        <p>
          Installation fingerprint:{' '}
          <code className="select-all">{fingerprint}</code>
        </p>
        {status === 'standalone' ? (
          <>
            <dl className="grid gap-3 rounded-md border p-4">
              <div>
                <dt className="text-muted-foreground">
                  Private HTTPS API origin
                </dt>
                <dd className="select-all break-all font-mono">
                  {apiUrl ?? 'Enter in Cloud'}
                </dd>
              </div>
              <div>
                <dt className="text-muted-foreground">gRPC host and port</dt>
                <dd className="select-all break-all font-mono">
                  {grpcHostPort ?? 'Enter in Cloud'}
                </dd>
              </div>
            </dl>
            <p>
              The setup link includes the installation’s public key and any
              addresses shown above. Share it only with the Cloud organization
              owner. Compare the fingerprint and addresses before approving.
            </p>
            <p className="text-muted-foreground">
              After setup, sign in through Cloud. The organization’s owners will
              have owner access to each imported tenant.
            </p>
            <p className="text-muted-foreground">
              Your operator will need to set a temporary secret and restart the
              API. The installation connects outbound. Your browser still needs
              access to the private HTTPS API.
            </p>
            <Button asChild>
              <a
                href={setupUrl(publicKey, { apiUrl, grpcHostPort })}
                target="_blank"
                rel="noopener noreferrer"
              >
                Continue to Hatchet Cloud
              </a>
            </Button>
          </>
        ) : (
          <p>
            {status === 'importing'
              ? 'Import is in progress.'
              : 'This installation is bound to Cloud.'}{' '}
            Check the setup page in Cloud for connection status.
          </p>
        )}
      </div>
    </div>
  );
}
