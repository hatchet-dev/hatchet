import { SetupCard, SetupScreen } from '@/components/layout/setup-card';
import { Button } from '@/components/v1/ui/button';
import { InlineError } from '@/components/v1/ui/inline-error';
import { Label } from '@/components/v1/ui/label';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/v1/ui/select';
import { useTenantRoles } from '@/hooks/use-tenant-roles';
import api from '@/lib/api';
import { useApiError } from '@/lib/hooks';
import { useUserUniverse } from '@/providers/user-universe';
import { appRoutes, cliAuthorizeRoute } from '@/router';
import { useMutation } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { useState } from 'react';

const DEFAULT_TOKEN_NAME = 'hatchet-cli';
const TOKEN_EXPIRES_IN = `${7 * 24 * 60 * 60}s`;

export default function CliAuthorize() {
  const {
    port,
    state,
    name,
    tenant: requestedTenant,
  } = cliAuthorizeRoute.useSearch();
  const navigate = useNavigate();
  const { isLoaded, tenantMemberships } = useUserUniverse();
  const [errors, setErrors] = useState<string[]>([]);
  const { handleApiError } = useApiError({ setErrors });

  const tenants = (tenantMemberships ?? []).flatMap((m) =>
    m.tenant ? [m.tenant] : [],
  );
  const [chosenTenantId, setTenantId] = useState<string>();
  // Derived rather than initial state: memberships may still be loading when
  // the page first renders.
  const tenantId =
    chosenTenantId ??
    tenants.find((t) => t.metadata.id === requestedTenant)?.metadata.id ??
    tenants[0]?.metadata.id;
  const role = tenantMemberships?.find(
    (m) => m.tenant?.metadata.id === tenantId,
  )?.role;
  const { can, isLoading: rolesLoading } = useTenantRoles({
    tenantId,
    membership: role,
  });
  const canCreateToken = !rolesLoading && can('ApiTokenCreate');
  const [returning, setReturning] = useState(false);

  const tokenName = name ?? DEFAULT_TOKEN_NAME;

  const createTokenMutation = useMutation({
    mutationKey: ['api-token:create:cli', tenantId],
    mutationFn: async (id: string) =>
      (
        await api.apiTokenCreate(id, {
          name: tokenName,
          expiresIn: TOKEN_EXPIRES_IN,
          ephemeral: true,
        })
      ).data,
    onSuccess: ({ token }) => {
      if (port === undefined || state === undefined) {
        return;
      }

      setReturning(true);
      // The fragment is never sent to a server, so the token stays out of
      // request logs; the CLI's page reads it and posts it to the CLI.
      const fragment = new URLSearchParams({ state, token });
      window.location.assign(
        `http://127.0.0.1:${port}/callback#${fragment.toString()}`,
      );
    },
    onError: handleApiError,
  });

  const cancel = () => navigate({ to: appRoutes.authenticatedRoute.to });

  if (port === undefined || state === undefined) {
    return (
      <SetupScreen>
        <SetupCard title="This login link is incomplete">
          <p className="text-sm text-muted-foreground">
            Run <code>hatchet login</code> again and open the link it prints.
          </p>
        </SetupCard>
      </SetupScreen>
    );
  }

  if (returning) {
    return (
      <SetupScreen>
        <SetupCard title="Returning to your terminal">
          <p className="text-sm text-muted-foreground">
            Sending the token to the Hatchet CLI...
          </p>
        </SetupCard>
      </SetupScreen>
    );
  }

  return (
    <SetupScreen>
      <SetupCard
        title="Log in to the Hatchet CLI"
        description={
          <>
            <code>{tokenName}</code> is asking for an API token.
          </>
        }
        footer={
          <>
            <Button variant="ghost" size="sm" onClick={cancel}>
              Cancel
            </Button>
            <Button
              size="sm"
              disabled={
                !tenantId || !canCreateToken || createTokenMutation.isPending
              }
              onClick={() => {
                if (tenantId) {
                  setErrors([]);
                  createTokenMutation.mutate(tenantId);
                }
              }}
            >
              Approve
            </Button>
          </>
        }
      >
        {!isLoaded ? (
          <p className="text-sm text-muted-foreground">Loading tenants...</p>
        ) : tenants.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            You are not a member of any tenants yet.
          </p>
        ) : (
          <div className="grid gap-2">
            <Label htmlFor="cli-authorize-tenant">Tenant</Label>
            <Select value={tenantId} onValueChange={setTenantId}>
              <SelectTrigger id="cli-authorize-tenant">
                <SelectValue placeholder="Select a tenant" />
              </SelectTrigger>
              <SelectContent>
                {tenants.map((t) => (
                  <SelectItem key={t.metadata.id} value={t.metadata.id}>
                    {t.name}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            {tenantId && !rolesLoading && !canCreateToken ? (
              <p className="text-xs text-destructive">
                Your role in this tenant cannot create API tokens. Ask a tenant
                admin to give you a role that can, such as Admin, or pick
                another tenant.
              </p>
            ) : (
              <p className="text-xs text-muted-foreground">
                Run <code>hatchet logout</code> to revoke.
              </p>
            )}
          </div>
        )}
        <InlineError errors={errors} className="mt-4" />
      </SetupCard>
    </SetupScreen>
  );
}
