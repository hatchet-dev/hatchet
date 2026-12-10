import { NewTenantSaverForm } from '@/components/forms/new-tenant-saver-form';
import { SetupScreen } from '@/components/layout/setup-card';
import { Button } from '@/components/v1/ui/button';
import { queries } from '@/lib/api';
import { useUserApi } from '@/lib/api/user-wrapper';
import { reloadToLogin, useRedirectOrNavigate } from '@/lib/redirect';
import queryClient from '@/query-client';
import { appRoutes } from '@/router';
import { useMutation } from '@tanstack/react-query';
import { useLoaderData } from '@tanstack/react-router';

export default function CreateTenant() {
  const redirectOrNavigate = useRedirectOrNavigate();
  const { userUpdateLogoutMutation } = useUserApi();
  const { organizations } = useLoaderData({
    from: '/onboarding/create-tenant',
  });

  const logoutMutation = useMutation({
    ...userUpdateLogoutMutation(),
    onSettled: () => {
      reloadToLogin();
    },
  });

  const defaultOrganizationId =
    organizations && organizations.length > 0
      ? organizations[0].metadata.id
      : undefined;

  return (
    <SetupScreen
      topRight={
        <Button
          variant="ghost"
          size="sm"
          onClick={() => logoutMutation.mutate()}
          disabled={logoutMutation.isPending}
        >
          Sign out
        </Button>
      }
    >
      <NewTenantSaverForm
        framed
        defaultOrganizationId={defaultOrganizationId}
        afterSave={(result) => {
          const tenantId =
            result.type === 'cloud'
              ? result.tenant.id
              : result.tenant.metadata.id;

          if (result.type === 'cloud') {
            void queryClient
              .prefetchQuery(queries.controlPlane.subscriptionPlans())
              .catch(() => {
                // Ignore prefetch errors; subscription plans will be fetched on demand if needed.
              });
          }

          void redirectOrNavigate({
            to: appRoutes.tenantOverviewRoute.to,
            params: { tenant: tenantId },
            replace: true,
          });
        }}
      />
    </SetupScreen>
  );
}
