import { TenantEnvironmentPicker } from './tenant-environment-picker';
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogTitle,
} from '@/components/v1/ui/dialog';
import type { OrganizationEnvironment } from '@/lib/api/generated/control-plane/data-contracts';
import { useOrganizationApi } from '@/lib/api/organization-wrapper';
import type { EnvironmentDraft } from '@/lib/environments';
import { useApiError } from '@/lib/hooks';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useCallback, useRef, useState } from 'react';

const ignoreHandled = () => undefined;

export function useInvalidateOrganizationEnvironments(organizationId: string) {
  const queryClient = useQueryClient();
  return useCallback(
    () =>
      Promise.all([
        queryClient.invalidateQueries({ queryKey: ['user-universe'] }),
        queryClient.invalidateQueries({ queryKey: ['organization:list'] }),
        queryClient.invalidateQueries({
          queryKey: ['organization:get', organizationId],
        }),
        queryClient.invalidateQueries({
          queryKey: ['organization:environments:list', organizationId],
        }),
      ]),
    [queryClient, organizationId],
  );
}

export function TenantEnvironmentDialog({
  open,
  onOpenChange,
  organizationId,
  tenantId,
  tenantName,
  environments,
  currentEnvironmentId,
  onCloseAutoFocus,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  organizationId: string;
  tenantId: string;
  tenantName: string;
  environments: OrganizationEnvironment[];
  currentEnvironmentId?: string;
  onCloseAutoFocus?: (event: Event) => void;
}) {
  const orgApi = useOrganizationApi();
  const invalidate = useInvalidateOrganizationEnvironments(organizationId);
  const [errors, setErrors] = useState<string[]>([]);
  const { handleApiError } = useApiError({ setErrors });

  const setEnvironment = useMutation({
    ...orgApi.tenantEnvironmentSetMutation(organizationId, tenantId),
    onError: handleApiError,
  });
  const createEnvironment = useMutation({
    ...orgApi.environmentCreateMutation(organizationId),
    onError: handleApiError,
  });

  // Retrying after a failed assignment must not create the same name again.
  const createdIds = useRef(new Map<string, string>());

  const assign = async (environmentId: string | null) => {
    setErrors([]);
    await setEnvironment.mutateAsync(environmentId);
    onOpenChange(false);
    void invalidate();
  };

  const createAndAssign = async (draft: EnvironmentDraft) => {
    setErrors([]);
    const key = draft.name.toLowerCase();
    let environmentId = createdIds.current.get(key);
    if (!environmentId) {
      environmentId = (await createEnvironment.mutateAsync(draft)).metadata.id;
      createdIds.current.set(key, environmentId);
      void invalidate();
    }
    await assign(environmentId);
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next) {
          setErrors([]);
        }
        onOpenChange(next);
      }}
    >
      <DialogContent
        className="max-w-[420px]"
        onCloseAutoFocus={onCloseAutoFocus}
      >
        <DialogTitle className="sr-only">
          Environment for {tenantName}
        </DialogTitle>
        <DialogDescription className="sr-only">
          Pick the environment label shown for this tenant.
        </DialogDescription>
        <TenantEnvironmentPicker
          key={open ? 'open' : 'closed'}
          tenantName={tenantName}
          environments={environments}
          currentEnvironmentId={currentEnvironmentId}
          isSaving={setEnvironment.isPending || createEnvironment.isPending}
          errors={errors}
          onSelectEnvironment={(id) => assign(id).catch(ignoreHandled)}
          onCreateEnvironment={(draft) =>
            createAndAssign(draft).catch(ignoreHandled)
          }
          onRemoveEnvironment={() => assign(null).catch(ignoreHandled)}
        />
      </DialogContent>
    </Dialog>
  );
}
