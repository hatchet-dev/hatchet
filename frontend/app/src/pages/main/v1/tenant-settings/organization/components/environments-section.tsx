import { EmptyState } from '@/components/v1/molecules/empty-state/empty-state';
import { EnvironmentsList } from '@/components/v1/molecules/environments/environments-list';
import { useInvalidateOrganizationEnvironments } from '@/components/v1/molecules/environments/tenant-environment-dialog';
import { Spinner } from '@/components/v1/ui/loading';
import type { OrganizationEnvironmentList } from '@/lib/api/generated/control-plane/data-contracts';
import { useOrganizationApi } from '@/lib/api/organization-wrapper';
import type { EnvironmentDraft } from '@/lib/environments';
import { useApiError } from '@/lib/hooks';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useState } from 'react';

export function EnvironmentsSection({
  organizationId,
  canManage,
}: {
  organizationId: string;
  canManage: boolean;
}) {
  const orgApi = useOrganizationApi();
  const queryClient = useQueryClient();
  const invalidate = useInvalidateOrganizationEnvironments(organizationId);
  const [errors, setErrors] = useState<string[]>([]);
  const { handleApiError } = useApiError({ setErrors });

  const listQuery = orgApi.environmentsListQuery(organizationId);
  const environmentsQuery = useQuery(listQuery);

  const onSettled = () => invalidate();
  const onMutate = () => setErrors([]);

  const createMutation = useMutation({
    ...orgApi.environmentCreateMutation(organizationId),
    onMutate,
    onError: handleApiError,
    onSettled,
  });
  const updateMutation = useMutation({
    ...orgApi.environmentUpdateMutation(organizationId),
    onMutate,
    onError: handleApiError,
    onSettled,
  });
  const deleteMutation = useMutation({
    ...orgApi.environmentDeleteMutation(organizationId),
    onMutate,
    onError: handleApiError,
    onSettled,
  });
  const reorderMutation = useMutation({
    ...orgApi.environmentsReorderMutation(organizationId),
    onMutate: async (environmentIds) => {
      setErrors([]);
      await queryClient.cancelQueries({ queryKey: listQuery.queryKey });
      const previous = queryClient.getQueryData<OrganizationEnvironmentList>(
        listQuery.queryKey,
      );
      if (previous) {
        const byId = new Map(previous.map((env) => [env.metadata.id, env]));
        queryClient.setQueryData<OrganizationEnvironmentList>(
          listQuery.queryKey,
          environmentIds.flatMap((id) => byId.get(id) ?? []),
        );
      }
      return { previous };
    },
    onError: (error, _ids, context) => {
      if (context?.previous) {
        queryClient.setQueryData(listQuery.queryKey, context.previous);
      }
      handleApiError(error);
    },
    onSettled,
  });

  if (environmentsQuery.isLoading) {
    return (
      <div className="flex justify-center py-8">
        <Spinner />
      </div>
    );
  }

  if (environmentsQuery.error) {
    return (
      <div className="py-8">
        <EmptyState
          title="Failed to load environments"
          description="Something went wrong fetching the environments for this organization. Try refreshing the page."
        />
      </div>
    );
  }

  return (
    <EnvironmentsList
      environments={environmentsQuery.data ?? []}
      canManage={canManage}
      errors={errors}
      onClearErrors={() => setErrors([])}
      isPending={
        createMutation.isPending ||
        updateMutation.isPending ||
        deleteMutation.isPending ||
        reorderMutation.isPending
      }
      onCreate={async (draft: EnvironmentDraft) => {
        await createMutation.mutateAsync(draft);
      }}
      onUpdate={async (environment, data) => {
        await updateMutation.mutateAsync({ environment, data });
      }}
      onDelete={async (id) => {
        await deleteMutation.mutateAsync(id);
      }}
      onReorder={(ids) => reorderMutation.mutate(ids)}
    />
  );
}
