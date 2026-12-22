import { Channel, ClientFactory } from 'nice-grpc';
import { EventsServiceClient } from '@hatchet/protoc/events/events';
import { createNodeTransport, type Transport } from '@clients/transport';
import HatchetError, { getErrorMessage, toHatchetError } from '@util/errors/hatchet-error';
import { ClientConfig } from '@clients/hatchet-client/client-config';
import { Logger } from '@hatchet/util/logger';
import { retrier } from '@hatchet/util/retrier';
import { applyNamespace } from '@hatchet/util/apply-namespace';
import { serializePayload } from '@hatchet/util/serialize-payload';
import { HatchetClient } from '@hatchet/v1';
import type {
  EventWithMetadata as CoreEventWithMetadata,
  PushEventOptions as CorePushEventOptions,
} from '@hatchet/core/types';
import { buildBulkPushEventRequest, buildPushEventRequest, createEventsRpc, LogLevel } from './rpc';

export type PushEventOptions = CorePushEventOptions & {
  /**
   * Whether to encrypt the payload with the client's `payload_encryptor` before sending it to Hatchet.
   * Event filters and the expressions of durable event waits cannot reference the payload of an encrypted event.
   */
  encryptPayload?: boolean;
};

export type EventWithMetadata<T> = CoreEventWithMetadata<T> & {
  /** Whether to encrypt this event's payload. Overrides `encryptPayload` of the bulk push options. */
  encryptPayload?: boolean;
};

export { LogLevel };

export class EventClient {
  config: ClientConfig;
  client: EventsServiceClient;
  retrier: typeof retrier;
  api: HatchetClient['api'];
  tenantId: string;

  logger: Logger;

  // The positional channel and factory parameters are part of the public constructor signature;
  // unary event calls go over the transport and do not use them.
  constructor(
    config: ClientConfig,
    _channel: Channel,
    _factory: ClientFactory,
    api: HatchetClient['api'],
    transport: Transport = createNodeTransport(config)
  ) {
    this.config = config;
    this.client = createEventsRpc(transport);
    this.logger = config.logger(`Dispatcher`, config.log_level);
    this.retrier = retrier;
    this.api = api;
    this.tenantId = config.tenant_id;
  }

  /**
   * @important This method is instrumented by HatchetInstrumentor._patchPushEvent.
   * Keep the signature in sync with the instrumentor wrapper.
   */
  push<T>(type: string, input: T, options: PushEventOptions = {}) {
    if (options.encryptPayload) {
      return this.encryptPayload(type, input).then((encryptedPayload) =>
        this.pushPayload(type, encryptedPayload, options)
      );
    }

    return this.pushPayload(type, input, options);
  }

  private pushPayload(type: string, payload: unknown, options: PushEventOptions) {
    const namespacedType = applyNamespace(type, this.config.namespace);
    const req = buildPushEventRequest(type, payload, options, this.config.namespace);

    return this.retrier(async () => this.client.push(req), this.logger, this.config.retrier)
      .then((result) => {
        this.logger.info(`Event pushed: ${namespacedType}`);
        return result;
      })
      .catch((e: unknown) => {
        throw toHatchetError(e);
      });
  }

  /**
   * @important This method is instrumented by HatchetInstrumentor._patchBulkPushEvent.
   * Keep the signature in sync with the instrumentor wrapper.
   */
  bulkPush<T>(type: string, inputs: EventWithMetadata<T>[], options: PushEventOptions = {}) {
    if (inputs.some((input) => input.encryptPayload ?? options.encryptPayload)) {
      return Promise.all(
        inputs.map(async (input) =>
          (input.encryptPayload ?? options.encryptPayload)
            ? { ...input, payload: await this.encryptPayload(type, input.payload) }
            : input
        )
      ).then((inputsToSend) => this.bulkPushPayloads(type, inputsToSend, options));
    }

    return this.bulkPushPayloads(type, inputs, options);
  }

  private bulkPushPayloads(
    type: string,
    inputs: EventWithMetadata<unknown>[],
    options: PushEventOptions
  ) {
    const namespacedType = applyNamespace(type, this.config.namespace);
    const req = buildBulkPushEventRequest(type, inputs, options, this.config.namespace);

    return this.retrier(async () => this.client.bulkPush(req), this.logger, this.config.retrier)
      .then((result) => {
        this.logger.info(`Bulk events pushed for type: ${namespacedType}`);
        return result;
      })
      .catch((e: unknown) => {
        throw toHatchetError(e);
      });
  }

  private encryptPayload(type: string, payload: unknown) {
    if (!this.config.payload_encryptor) {
      throw new HatchetError(
        `The \`${type}\` event sets \`encryptPayload: true\`, but no \`payload_encryptor\` is set on the client config.`
      );
    }

    return this.config.payload_encryptor.encryptInput(serializePayload(payload));
  }

  async putLog(
    taskRunExternalId: string,
    log: string,
    level?: LogLevel,
    taskRetryCount?: number,
    metadata?: Record<string, unknown>
  ) {
    const createdAt = new Date();

    if (log.length > 1_000) {
      this.logger.warn(`log is too long, skipping: ${log.length} characters`);
      return;
    }

    //  fire and forget the log
    await this.client
      .putLog({
        taskRunExternalId,
        createdAt,
        message: log,
        level: level || LogLevel.INFO,
        taskRetryCount,
        metadata: metadata ? serializePayload(metadata) : undefined,
      })
      .catch((e: unknown) => {
        this.logger.warn(`Could not put log: ${getErrorMessage(e)}`);
      });
  }

  async putStream(taskRunExternalId: string, data: string | Uint8Array, index: number | undefined) {
    const createdAt = new Date();

    let dataBytes: Uint8Array;
    if (typeof data === 'string') {
      dataBytes = new TextEncoder().encode(data);
    } else if (data instanceof Uint8Array) {
      dataBytes = data;
    } else {
      throw new Error('Invalid data type. Expected string or Uint8Array.');
    }

    retrier(
      async () =>
        this.client.putStreamEvent({
          taskRunExternalId,
          createdAt,
          message: dataBytes,
          eventIndex: index,
        }),
      this.logger
    ).catch((e: unknown) => {
      this.logger.warn(`Could not put log: ${getErrorMessage(e)}`);
    });
  }

  async list(opts?: Parameters<typeof this.api.v1EventList>[1]) {
    const { data } = await this.api.v1EventList(this.tenantId, opts);
    return data;
  }
}
