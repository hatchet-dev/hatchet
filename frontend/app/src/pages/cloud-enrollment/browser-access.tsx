import { checkBrowserAccess } from './api';
import { localNetworkPermission } from './enrollment';
import { SetupChecklist } from './setup-checklist';
import type { BrowserState } from './setup-checklist';
import { EnrollmentCard } from './shared';
import { Button } from '@/components/v1/ui/button';
import { useUserUniverse } from '@/providers/user-universe';
import { appRoutes } from '@/router';
import { Link, useNavigate } from '@tanstack/react-router';
import { useEffect, useState } from 'react';
import type { ReactNode } from 'react';

export function BrowserAccess({
  origin,
  tenantId,
  approved,
  description,
  refresh,
}: {
  origin: string;
  tenantId?: string;
  approved: boolean;
  description: ReactNode;
  refresh: () => void;
}) {
  const { invalidate } = useUserUniverse();
  const navigate = useNavigate();
  const [state, setState] = useState<BrowserState>(
    tenantId ? 'checking' : 'missing',
  );
  useEffect(() => {
    if (!tenantId) {
      return;
    }
    let stale = false;
    async function start(id: string) {
      const permission = await localNetworkPermission();
      if (stale) {
        return;
      }
      if (permission === 'denied' || permission === 'prompt') {
        setState(permission);
        return;
      }
      // A bookmarked status URL has no record of the endpoint the user reviewed.
      if (!approved) {
        setState('open');
        return;
      }
      try {
        await checkBrowserAccess(id, origin);
        if (stale) {
          return;
        }
        await invalidate();
        if (!stale) {
          setState('verified');
        }
      } catch {
        if (!stale) {
          setState('failed');
        }
      }
    }
    void start(tenantId);
    return () => {
      stale = true;
    };
  }, [approved, tenantId, origin, invalidate]);

  async function openTenant(id: string) {
    setState('checking');
    try {
      await checkBrowserAccess(id, origin);
      await invalidate();
      await navigate({
        to: appRoutes.tenantRunsRoute.to,
        params: { tenant: id },
      });
    } catch {
      setState(
        (await localNetworkPermission()) === 'denied' ? 'denied' : 'failed',
      );
    }
  }

  const checking = state === 'checking';
  const verified = state === 'verified';
  const retry = state === 'failed' || state === 'denied';
  return (
    <EnrollmentCard
      title={verified ? 'Setup complete' : 'Installation setup'}
      description={description}
      footer={
        !tenantId ? (
          <Button size="sm" onClick={refresh} variant="outline">
            Refresh status
          </Button>
        ) : verified ? (
          <Button asChild size="sm">
            <Link
              to={appRoutes.tenantRunsRoute.to}
              params={{ tenant: tenantId }}
              preload={false}
            >
              Open tenant
            </Link>
          </Button>
        ) : (
          !checking && (
            <Button size="sm" onClick={() => void openTenant(tenantId)}>
              {retry ? 'Retry' : 'Open tenant'}
            </Button>
          )
        )
      }
    >
      <SetupChecklist status="connected" browser={state} />
      {state === 'missing' ? (
        <p>
          Waiting for a tenant. Confirm you have access to an imported tenant,
          then refresh.
        </p>
      ) : verified ? (
        <p>
          Tenant sign-in verified. Stay connected to your private network to
          access this tenant through Hatchet Cloud.
        </p>
      ) : (
        <div className="space-y-2">
          <p className="text-muted-foreground">
            Private API{' '}
            <code className="break-all text-foreground">{origin}</code>
          </p>
          {state === 'failed' && (
            <>
              <p role="alert">
                Check your VPN and tenant access, then retry. Your installation
                is still connected.
              </p>
              <details>
                <summary className="cursor-pointer font-medium">
                  Troubleshooting for operators
                </summary>
                <p className="mt-2 text-muted-foreground">
                  Check private DNS, TLS and the approved API address. Allow
                  https://cloud.hatchet.run and the Authorization and
                  X-Exchange-Token headers in the API’s CORS settings.
                </p>
              </details>
            </>
          )}
          {state === 'denied' && (
            <p>
              Local network access is blocked. Allow access for Hatchet Cloud in
              your browser’s site settings, then retry.
            </p>
          )}
          {state === 'prompt' && (
            <p>
              Allow local network access when prompted so your browser can reach
              the private API.
            </p>
          )}
          {(state === 'open' || state === 'prompt' || (retry && !approved)) && (
            <p>
              Confirm this is your API. Opening the tenant sends a tenant-scoped
              sign-in token directly to this address.
            </p>
          )}
        </div>
      )}
      <p className="border-t pt-4 text-muted-foreground">
        <span className="font-medium text-foreground">Operator cleanup</span> ·
        Remove{' '}
        <code className="inline-block max-w-full select-all break-all text-xs">
          HATCHET_CLOUD_ENROLLMENT_TOKEN
        </code>{' '}
        from the deployment.
      </p>
    </EnrollmentCard>
  );
}
