import { useCurrentTenantId } from '@/hooks/use-tenant';
import type { V1CreateOutboundWebhookRequest } from '@/lib/api';
import api, { queries, V1OutboundWebhookEventType } from '@/lib/api';
import { useApiError } from '@/lib/hooks';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { z } from 'zod';

export const useOutboundWebhooks = () => {
  const queryClient = useQueryClient();
  const { tenantId } = useCurrentTenantId();
  const { handleApiError } = useApiError();
  const listQuery = queries.v1OutboundWebhooks.list(tenantId);

  const { data, isLoading, error } = useQuery(listQuery);

  const invalidateList = () =>
    queryClient.invalidateQueries({ queryKey: listQuery.queryKey });

  const { mutate: createOutboundWebhook, isPending: isCreatePending } =
    useMutation({
      mutationFn: async (webhook: V1CreateOutboundWebhookRequest) =>
        api.v1OutboundWebhookCreate(tenantId, webhook),
      onSuccess: invalidateList,
      onError: handleApiError,
    });

  const { mutate: deleteOutboundWebhook, isPending: isDeletePending } =
    useMutation({
      mutationFn: async (webhookName: string) =>
        api.v1OutboundWebhookDelete(tenantId, encodeURIComponent(webhookName)),
      onSuccess: invalidateList,
      onError: handleApiError,
    });

  return {
    data: data?.rows ?? [],
    isLoading,
    error,
    createOutboundWebhook,
    isCreatePending,
    deleteOutboundWebhook,
    isDeletePending,
  };
};

export const useWorkflowsForOutboundWebhooks = () => {
  const { tenantId } = useCurrentTenantId();
  const { data } = useQuery(queries.workflows.list(tenantId, { limit: 200 }));

  return data?.rows ?? [];
};

export const outboundWebhookFormSchema = z.object({
  name: z.string().min(1, 'Name is required'),
  workflowId: z.string().min(1, 'Workflow is required'),
  destinationUrl: z
    .string()
    .url('Must be a valid URL')
    .regex(/^https?:\/\//, 'Must be an http or https URL'),
  subscriptions: z
    .array(z.nativeEnum(V1OutboundWebhookEventType))
    .min(1, 'Select at least one event'),
  signingSecret: z.string().min(32, 'Must be at least 32 characters'),
});

export type OutboundWebhookFormData = z.infer<typeof outboundWebhookFormSchema>;
