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
  const updateEnvironment = useMutation({
    ...orgApi.environmentUpdateMutation(organizationId),
    onError: handleApiError,
  });

  // Retrying after a failed assignment must not create the same name again,
  // but must keep label and color edits made since the first attempt.
  const created = useRef(
    new Map<string, { id: string; draft: EnvironmentDraft }>(),
  );

  const assign = async (environmentId: string | null) => {
    setErrors([]);
    await setEnvironment.mutateAsync(environmentId);
    onOpenChange(false);
    void invalidate();
  };

  const createAndAssign = async (draft: EnvironmentDraft) => {
    setErrors([]);
    const key = draft.name.toLowerCase();
    const previous = created.current.get(key);
    let environmentId = previous?.id;
    if (!environmentId) {
      environmentId = (await createEnvironment.mutateAsync(draft)).metadata.id;
      void invalidate();
    } else if (
      previous &&
      (previous.draft.shortName !== draft.shortName ||
        previous.draft.color !== draft.color)
    ) {
      await updateEnvironment.mutateAsync({
        environment: environmentId,
        data: { shortName: draft.shortName, color: draft.color },
      });
      void invalidate();
    }
    created.current.set(key, { id: environmentId, draft });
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
          isSaving={
            setEnvironment.isPending ||
            createEnvironment.isPending ||
            updateEnvironment.isPending
          }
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
