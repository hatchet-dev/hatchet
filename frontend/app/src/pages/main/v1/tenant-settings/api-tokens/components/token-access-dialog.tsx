import { GrantedCapabilityList } from './granted-capability-list';
import {
  DialogContent,
  DialogHeader,
  DialogTitle,
} from '@/components/v1/ui/dialog';
import type { APIToken } from '@/lib/api';
import type { CapabilityCatalog } from '@/lib/api-token-capabilities';
import { tokenGrantedCapabilities } from '@/lib/api-token-capabilities';

export function TokenAccessDialog({
  token,
  access,
  catalog,
}: {
  token: APIToken;
  access: string;
  catalog: CapabilityCatalog;
}) {
  const granted = tokenGrantedCapabilities(token, catalog);

  return (
    <DialogContent className="max-h-[90dvh] w-fit min-w-[500px] max-w-[80%] overflow-y-auto">
      <DialogHeader>
        <DialogTitle>Token access</DialogTitle>
      </DialogHeader>
      <div className="grid gap-1 text-sm">
        <span className="font-medium">{token.name}</span>
        <span className="text-muted-foreground">
          {access}: {granted.size} of {catalog.selectable.length} capabilities
        </span>
      </div>
      <GrantedCapabilityList catalog={catalog} granted={granted} />
    </DialogContent>
  );
}
