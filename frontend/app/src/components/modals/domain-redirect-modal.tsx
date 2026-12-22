import { ThemeProvider } from '@/components/hooks/use-theme';
import { Button } from '@/components/v1/ui/button';
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogTitle,
} from '@/components/v1/ui/dialog';
import { HatchetLogo } from '@/components/v1/ui/hatchet-logo';
import { Loading } from '@/components/v1/ui/loading';
import { config } from '@/config';
import useControlPlane from '@/hooks/use-control-plane';
import { cloudApi } from '@/lib/api/api';
import { REDIRECT_TARGET_KEY } from '@/lib/redirect';
import {
  buildRedirectFrontendHref,
  enrollmentDashboardUrl,
  parseRedirectFrontendOrigin,
} from '@/lib/redirect-frontend-host';
import useApiMeta from '@/pages/auth/hooks/use-api-meta';
import { useQuery } from '@tanstack/react-query';
import type { PropsWithChildren } from 'react';

// Check public metadata before mounting the router: the old session no longer
// works after binding, and auth loaders would replace the bookmarked path.
export function EnrollmentGate({ children }: PropsWithChildren) {
  const { cloudFrontendUrl, isLoading } = useApiMeta({
    watchEnrollment: true,
  });
  if (isLoading) {
    return <Loading className="items-center justify-center" />;
  }
  if (!cloudFrontendUrl) {
    return children;
  }
  const target = enrollmentDashboardUrl(
    cloudFrontendUrl,
    window.location,
    config.BASE_PATH,
  );
  if (!target) {
    return children;
  }
  return (
    <ThemeProvider defaultTheme="dark" storageKey="vite-ui-theme">
      <RedirectDialog target={target} enrolled />
    </ThemeProvider>
  );
}

// Probe legacy cloud metadata only for the domain-move redirect host. This is
// intentionally not used as a deployment-mode flag — control plane status is.
const redirectFrontendHostQuery = {
  queryKey: ['cloud-metadata:redirect-frontend-host'] as const,
  queryFn: async (): Promise<string | null> => {
    try {
      const res = await cloudApi.metadataGet();
      return res.data?.redirectFrontendHost?.trim() || null;
    } catch {
      return null;
    }
  },
  retry: false as const,
  staleTime: 60_000,
};

export function DomainRedirectModal() {
  const { isControlPlaneEnabled, isControlPlaneLoading } = useControlPlane();

  const { data: redirectFrontendHost } = useQuery({
    ...redirectFrontendHostQuery,
    // Already on control plane → never show / probe. Legacy cloud hosts (no
    // control plane) are the only deployments that need this modal.
    enabled: !isControlPlaneLoading && !isControlPlaneEnabled,
  });

  const target =
    redirectFrontendHost && parseRedirectFrontendOrigin(redirectFrontendHost);
  if (
    !target ||
    typeof window === 'undefined' ||
    target.origin === window.location.origin
  ) {
    return null;
  }
  return (
    <RedirectDialog
      target={
        new URL(
          buildRedirectFrontendHref(
            target,
            window.location,
            sessionStorage.getItem(REDIRECT_TARGET_KEY),
          ),
        )
      }
    />
  );
}

function RedirectDialog({
  target,
  enrolled = false,
}: {
  target: URL;
  enrolled?: boolean;
}) {
  return (
    <Dialog open>
      <DialogContent
        className="max-w-lg text-center"
        onEscapeKeyDown={(event) => event.preventDefault()}
        onInteractOutside={(event) => event.preventDefault()}
      >
        <div className="flex flex-col items-center gap-6">
          <HatchetLogo variant="mark" className="h-10 w-10" />
          <div className="space-y-2">
            <DialogTitle className="text-center text-2xl">
              {enrolled
                ? 'Sign in through Hatchet Cloud'
                : 'We moved Hatchet Cloud'}
            </DialogTitle>
            <DialogDescription className="text-center text-base text-muted-foreground">
              {enrolled ? (
                <>
                  Your organization now manages sign-in at{' '}
                  <strong>{target.host}</strong>. Your workflows still run on
                  your infrastructure. Stay connected to your private network to
                  access them.
                </>
              ) : (
                <>
                  Your dashboard now lives on{' '}
                  <a
                    href={target.href}
                    className="text-primary underline-offset-4 hover:underline"
                  >
                    {target.host}
                  </a>
                  . <br />
                  <br /> We&apos;re making this change to unlock new features
                  like multi-region support and improved performance.
                </>
              )}
            </DialogDescription>
          </div>
          <div className="flex w-full flex-col gap-2">
            <Button className="w-full" asChild>
              <a href={target.href} referrerPolicy="no-referrer">
                {enrolled ? 'Continue to Hatchet Cloud' : 'Take me there'}{' '}
                &rarr;
              </a>
            </Button>
          </div>
        </div>
      </DialogContent>
    </Dialog>
  );
}
