import {
  V1CreateOutboundWebhookRequest,
  V1CreateWebhookRequest,
  V1CreateWebhookRequestBase,
  V1OutboundWebhook,
  V1OutboundWebhookEventType,
  V1OutboundWebhookList,
  V1UpdateWebhookRequest,
  V1Webhook,
  V1WebhookAuthType,
  V1WebhookList,
  V1WebhookSourceName,
  V1WebhookAPIKeyAuth,
  V1WebhookBasicAuth,
  V1WebhookHMACAuth,
} from '@hatchet/clients/rest/generated/data-contracts';
import type { RestApi, RestClientDeps } from '@hatchet/clients/rest/rest-api';

export type CreateWebhookOptions = V1CreateWebhookRequestBase & {
  auth: V1WebhookBasicAuth | V1WebhookAPIKeyAuth | V1WebhookHMACAuth;
};

export type OutboundWebhookEventType = `${V1OutboundWebhookEventType}`;

export type CreateOutboundWebhookOptions = Omit<V1CreateOutboundWebhookRequest, 'subscriptions'> & {
  /** The task events that cause a request to be sent to the destination URL. */
  subscriptions: OutboundWebhookEventType[];
};

export type TaskWebhookData = {
  task_external_id: string;
  retry_count: number;
  task_name: string;
  step_id: string;
  workflow_run_id: string;
};

export type TaskStartedWebhookData = TaskWebhookData & {
  worker_id: string | null;
  /** RFC 3339 timestamp in UTC. */
  assigned_at: string | null;
  /** RFC 3339 timestamp in UTC. */
  acked_at: string;
};

export type TaskFailedWebhookData = TaskWebhookData & {
  reason:
    | 'error'
    | 'execution-timed-out'
    | 'scheduling-timed-out'
    | 'max-reassignments-reached'
    | 'expression-evaluation-failed';
};

type WebhookPayload<EventType extends OutboundWebhookEventType, Data> = {
  event_type: EventType;
  timestamp_unix_seconds: number;
  workflow_id: string;
  data: Data;
};

export type TaskStartedWebhookPayload = WebhookPayload<'task-started', TaskStartedWebhookData>;
export type TaskCompletedWebhookPayload = WebhookPayload<'task-completed', TaskWebhookData>;
export type TaskFailedWebhookPayload = WebhookPayload<'task-failed', TaskFailedWebhookData>;
export type TaskCancelledWebhookPayload = WebhookPayload<'task-cancelled', TaskWebhookData>;

/** The body of an outbound webhook request. Check `event_type` to narrow the type of `data`. */
export type OutboundWebhookPayload =
  | TaskStartedWebhookPayload
  | TaskCompletedWebhookPayload
  | TaskFailedWebhookPayload
  | TaskCancelledWebhookPayload;

function getAuthType(
  auth: V1WebhookBasicAuth | V1WebhookAPIKeyAuth | V1WebhookHMACAuth
): V1WebhookAuthType {
  if ('username' in auth && 'password' in auth) {
    return V1WebhookAuthType.BASIC;
  }
  if ('headerName' in auth && 'apiKey' in auth) {
    return V1WebhookAuthType.API_KEY;
  }
  if (
    'signingSecret' in auth &&
    'signatureHeaderName' in auth &&
    'algorithm' in auth &&
    'encoding' in auth
  ) {
    return V1WebhookAuthType.HMAC;
  }
  throw new Error('Invalid webhook auth');
}

function toCreateWebhookRequest(options: CreateWebhookOptions): V1CreateWebhookRequest {
  const { auth, ...base } = options;
  const authType = getAuthType(auth);
  return { ...base, authType, auth } as V1CreateWebhookRequest;
}

/**
 * Client for managing incoming and outbound webhooks in Hatchet.
 *
 * Incoming webhooks allow external systems to trigger Hatchet workflows by sending
 * HTTP requests to dedicated endpoints. This enables real-time integration
 * with third-party services like GitHub, Stripe, Slack, or any system that
 * can send webhook events.
 *
 * Outbound webhooks send HTTP requests from Hatchet to a URL you choose when
 * tasks change state. They are managed with the methods ending in `Outbound`.
 */
export class WebhooksClient {
  api: RestApi;
  tenantId: string;

  constructor(client: RestClientDeps) {
    this.api = client.api;
    this.tenantId = client.tenantId;
  }

  /**
   * Lists all webhooks for the current tenant.
   * @param options - The options for the list operation.
   * @returns A promise that resolves to the list of webhooks.
   */
  async list(options?: {
    limit?: number;
    offset?: number;
    webhookNames?: string[];
    sourceNames?: V1WebhookSourceName[];
  }): Promise<V1WebhookList> {
    const response = await this.api.v1WebhookList(this.tenantId, {
      limit: options?.limit,
      offset: options?.offset,
      webhookNames: options?.webhookNames,
      sourceNames: options?.sourceNames,
    });
    return response.data;
  }

  /**
   * Gets a webhook by its name.
   * @param webhookName - The name of the webhook to get.
   * @returns A promise that resolves to the webhook.
   */
  async get(webhookName: string): Promise<V1Webhook> {
    const response = await this.api.v1WebhookGet(this.tenantId, webhookName);
    return response.data;
  }

  /**
   * Creates a new webhook.
   * @param request - The request options for the create operation.
   * @returns A promise that resolves to the created webhook.
   */
  async create(request: CreateWebhookOptions): Promise<V1Webhook> {
    const payload = toCreateWebhookRequest(request);
    const response = await this.api.v1WebhookCreate(this.tenantId, payload);
    return response.data;
  }

  /**
   * Updates a webhook by its name.
   * @param webhookName - The name of the webhook to update.
   * @param options - The options for the update operation.
   * @returns A promise that resolves to the updated webhook.
   */
  async update(
    webhookName: string,
    options: Partial<V1UpdateWebhookRequest> = {}
  ): Promise<V1Webhook> {
    const response = await this.api.v1WebhookUpdate(this.tenantId, webhookName, {
      eventKeyExpression: options.eventKeyExpression,
      scopeExpression: options.scopeExpression,
      staticPayload: options.staticPayload,
    });
    return response.data;
  }

  /**
   * Deletes a webhook by its name.
   * @param webhookName - The name of the webhook to delete.
   * @returns A promise that resolves to the deleted webhook.
   */
  async delete(webhookName: string): Promise<V1Webhook> {
    const response = await this.api.v1WebhookDelete(this.tenantId, webhookName);
    return response.data;
  }

  /**
   * Lists all outbound webhooks for the current tenant.
   * @returns A promise that resolves to the list of outbound webhooks.
   */
  async listOutbound(): Promise<V1OutboundWebhookList> {
    const response = await this.api.v1OutboundWebhookList(this.tenantId);
    return response.data;
  }

  /**
   * Creates an outbound webhook, which sends a request to a URL when one of the subscribed events
   * happens to a task in the workflow. If an outbound webhook with this name already exists, it is
   * overwritten.
   * @param options - The options for the create operation.
   * @returns A promise that resolves to the created outbound webhook.
   */
  async createOutbound(options: CreateOutboundWebhookOptions): Promise<V1OutboundWebhook> {
    const response = await this.api.v1OutboundWebhookCreate(this.tenantId, {
      ...options,
      subscriptions: options.subscriptions as V1OutboundWebhookEventType[],
    });
    return response.data;
  }

  /**
   * Deletes an outbound webhook by its name.
   * @param webhookName - The name of the outbound webhook to delete.
   * @returns A promise that resolves to the deleted outbound webhook.
   */
  async deleteOutbound(webhookName: string): Promise<V1OutboundWebhook> {
    const response = await this.api.v1OutboundWebhookDelete(
      this.tenantId,
      encodeURIComponent(webhookName)
    );
    return response.data;
  }
}
