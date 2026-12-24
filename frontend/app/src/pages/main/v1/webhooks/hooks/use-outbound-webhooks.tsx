import type { WebhookAuthFormData } from './use-webhooks';
import { webhookAuthFormSchema } from './use-webhooks';
import { useCurrentTenantId } from '@/hooks/use-tenant';
import type { V1CreateOutboundWebhookRequest } from '@/lib/api';
import api, {
  queries,
  V1OutboundWebhookEventType,
  V1WebhookAuthType,
} from '@/lib/api';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { z } from 'zod';

export const useOutboundWebhooks = () => {
  const queryClient = useQueryClient();
  const { tenantId } = useCurrentTenantId();
  const listQuery = queries.v1OutboundWebhooks.list(tenantId);

  const { data, isLoading } = useQuery(listQuery);

  const invalidateList = () =>
    queryClient.invalidateQueries({ queryKey: listQuery.queryKey });

  const { mutate: createOutboundWebhook, isPending: isCreatePending } =
    useMutation({
      mutationFn: async (webhook: V1CreateOutboundWebhookRequest) =>
        api.v1OutboundWebhookCreate(tenantId, webhook),
      onSuccess: invalidateList,
    });

  const { mutate: deleteOutboundWebhook, isPending: isDeletePending } =
    useMutation({
      mutationFn: async (webhookName: string) =>
        api.v1OutboundWebhookDelete(tenantId, webhookName),
      onSuccess: invalidateList,
    });

  return {
    data: data?.rows ?? [],
    isLoading,
    createOutboundWebhook,
    isCreatePending,
    deleteOutboundWebhook,
    isDeletePending,
  };
};

const requiredAuthFields: Record<
  V1WebhookAuthType,
  (keyof WebhookAuthFormData)[]
> = {
  [V1WebhookAuthType.BASIC]: ['username', 'password'],
  [V1WebhookAuthType.API_KEY]: ['headerName', 'apiKey'],
  [V1WebhookAuthType.HMAC]: [
    'algorithm',
    'encoding',
    'signatureHeaderName',
    'signingSecret',
  ],
};

export const outboundWebhookFormSchema = webhookAuthFormSchema
  .extend({
    name: z.string().min(1, 'Name is required'),
    destinationUrl: z
      .string()
      .url('Must be a valid URL')
      .regex(/^https?:\/\//, 'Must be an http or https URL'),
    subscriptions: z
      .array(z.nativeEnum(V1OutboundWebhookEventType))
      .min(1, 'Select at least one event'),
  })
  .refine(
    (data) => requiredAuthFields[data.authType].every((field) => data[field]),
    { message: 'All authentication fields are required', path: ['authType'] },
  );

export type OutboundWebhookFormData = z.infer<typeof outboundWebhookFormSchema>;
