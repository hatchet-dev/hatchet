import { useCurrentTenantId, useTenantDetails } from '@/hooks/use-tenant';
import type { V1CreateWebhookRequest, V1UpdateWebhookRequest } from '@/lib/api';
import api, {
  queries,
  V1WebhookAuthType,
  V1WebhookHMACAlgorithm,
  V1WebhookHMACEncoding,
  V1WebhookSourceName,
} from '@/lib/api';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { z } from 'zod';

export const useWebhooks = (onDeleteSuccess?: () => void) => {
  const queryClient = useQueryClient();
  const { tenantId } = useCurrentTenantId();
  const { tenant } = useTenantDetails();

  const { data, isLoading, error } = useQuery({
    ...queries.v1Webhooks.list(tenantId),
  });

  const { mutate: deleteWebhook, isPending: isDeletePending } = useMutation({
    mutationFn: async ({ webhookName }: { webhookName: string }) =>
      api.v1WebhookDelete(tenantId, webhookName),
    onSuccess: async () => {
      if (onDeleteSuccess) {
        onDeleteSuccess();
      }

      const queryKey = queries.v1Webhooks.list(tenantId).queryKey;
      await queryClient.invalidateQueries({
        queryKey,
      });
    },
  });

  const { mutate: createWebhook, isPending: isCreatePending } = useMutation({
    mutationFn: async (webhookData: V1CreateWebhookRequest) =>
      api.v1WebhookCreate(tenantId, webhookData),
    onSuccess: async () => {
      const queryKey = queries.v1Webhooks.list(tenantId).queryKey;
      await queryClient.invalidateQueries({
        queryKey,
      });
    },
  });

  const { mutate: updateWebhook, isPending: isUpdatePending } = useMutation({
    mutationFn: async ({
      webhookName,
      webhookData,
    }: {
      webhookName: string;
      webhookData: V1UpdateWebhookRequest;
    }) => api.v1WebhookUpdate(tenantId, webhookName, webhookData),
    onSuccess: async () => {
      const queryKey = queries.v1Webhooks.list(tenantId).queryKey;
      await queryClient.invalidateQueries({
        queryKey,
      });
    },
  });

  const createWebhookURL = (name: string) => {
    const suffix = `/api/v1/stable/tenants/${tenantId}/webhooks/${name}`;

    // if the tenant has a serverUrl defined, use that to construct the webhook URL. Otherwise, fall back to using the current window location
    if (tenant?.serverUrl) {
      return `${tenant.serverUrl}${suffix}`;
    }

    return `${window.location.origin}${suffix}`;
  };

  return {
    data: data?.rows || [],
    isLoading,
    error,
    createWebhookURL,
    mutations: {
      deleteWebhook,
      isDeletePending,
      createWebhook,
      isCreatePending,
      updateWebhook,
      isUpdatePending,
    },
  };
};

const optionalJsonString = z
  .string()
  .optional()
  .refine(
    (val) => {
      if (!val || val.trim() === '') {
        return true;
      }
      try {
        JSON.parse(val);
        return true;
      } catch {
        return false;
      }
    },
    { message: 'Must be valid JSON' },
  );

export const webhookAuthFormSchema = z.object({
  authType: z.nativeEnum(V1WebhookAuthType),
  username: z.string().optional(),
  password: z.string().optional(),
  headerName: z.string().optional(),
  apiKey: z.string().optional(),
  signingSecret: z.string().optional(),
  algorithm: z.nativeEnum(V1WebhookHMACAlgorithm).optional(),
  encoding: z.nativeEnum(V1WebhookHMACEncoding).optional(),
  signatureHeaderName: z.string().optional(),
});

export type WebhookAuthFormData = z.infer<typeof webhookAuthFormSchema>;

export const webhookFormSchema = webhookAuthFormSchema.extend({
  sourceName: z.nativeEnum(V1WebhookSourceName),
  name: z.string().min(1, 'Name expression is required'),
  eventKeyExpression: z.string().min(1, 'Event key expression is required'),
  scopeExpression: z.string().optional(),
  staticPayload: optionalJsonString,
  returnEventAsResponsePayload: z.boolean().optional(),
});

export type WebhookFormData = z.infer<typeof webhookFormSchema>;

export const webhookUpdateFormSchema = z.object({
  eventKeyExpression: z.string().min(1, 'Event key expression is required'),
  scopeExpression: z.string().optional(),
  staticPayload: optionalJsonString,
  returnEventAsResponsePayload: z.boolean().optional(),
});

export type WebhookUpdateFormData = z.infer<typeof webhookUpdateFormSchema>;

export const buildWebhookAuth = (data: WebhookAuthFormData) => {
  switch (data.authType) {
    case V1WebhookAuthType.BASIC:
      if (!data.username || !data.password) {
        throw new Error('Username and password are required for basic auth');
      }

      return {
        authType: data.authType,
        auth: {
          username: data.username,
          password: data.password,
        },
      };
    case V1WebhookAuthType.API_KEY:
      if (!data.headerName || !data.apiKey) {
        throw new Error(
          'Header name and API key are required for API key auth',
        );
      }

      return {
        authType: data.authType,
        auth: {
          headerName: data.headerName,
          apiKey: data.apiKey,
        },
      };
    case V1WebhookAuthType.HMAC:
      if (
        !data.algorithm ||
        !data.encoding ||
        !data.signatureHeaderName ||
        !data.signingSecret
      ) {
        throw new Error(
          'Algorithm, encoding, signature header name, and signing secret are required for HMAC auth',
        );
      }

      return {
        authType: data.authType,
        auth: {
          algorithm: data.algorithm,
          encoding: data.encoding,
          signatureHeaderName: data.signatureHeaderName,
          signingSecret: data.signingSecret,
        },
      };
    default: {
      const exhaustiveCheck: never = data.authType;
      throw new Error(`Unhandled auth type: ${exhaustiveCheck}`);
    }
  }
};
