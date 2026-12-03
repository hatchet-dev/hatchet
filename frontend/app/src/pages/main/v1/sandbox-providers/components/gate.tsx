import { SUPPORT_URL } from '../lib/kinds';
import { Button } from '@/components/v1/ui/button';
import { Loading } from '@/components/v1/ui/loading';
import useControlPlane from '@/hooks/use-control-plane';
import { useTenantEntitlements } from '@/hooks/use-tenant-entitlements';
import type { ReactNode } from 'react';

export const SandboxGate = ({ children }: { children: ReactNode }) => {
  const { isSelfHosted } = useControlPlane();
  const { entitlements, isLoading } = useTenantEntitlements();

  if (isLoading) {
    return <Loading />;
  }

  if (entitlements?.sandboxOperator) {
    return <>{children}</>;
  }

  return (
    <div className="flex h-full flex-1 items-center justify-center p-4">
      <div className="max-w-lg space-y-3 text-center">
        <h3 className="text-lg font-semibold">Sandboxes are not enabled</h3>
        <p className="text-sm text-muted-foreground">
          {isSelfHosted
            ? 'Sandboxes are not enabled yet. Set tenant_entitlement.sandbox_operator for the tenant (new tenants get it with SERVER_DEFAULT_TENANT_ENTITLEMENT_SANDBOX_OPERATOR=true) and enable the operator on the engine with SERVER_SANDBOX_OPERATOR_ENABLED=true.'
            : 'Sandboxes are not enabled for this tenant. Contact support to turn them on.'}
        </p>
        {!isSelfHosted && (
          <Button asChild size="sm" variant="outline">
            <a href={SUPPORT_URL}>Contact support</a>
          </Button>
        )}
      </div>
    </div>
  );
};
