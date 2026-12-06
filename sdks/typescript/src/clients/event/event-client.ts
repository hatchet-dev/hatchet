import { Channel, ClientFactory, Status } from 'nice-grpc';
import { EventsServiceClient, PutLogRequest } from '@hatchet/protoc/events/events';
import { createNodeTransport, type Transport } from '@clients/transport';
import { getErrorMessage, toHatchetError } from '@util/errors/hatchet-error';
import { ClientConfig } from '@clients/hatchet-client/client-config';
import { Logger } from '@hatchet/util/logger';
import { retrier } from '@hatchet/util/retrier';
import { applyNamespace } from '@hatchet/util/apply-namespace';
import { serializePayload } from '@hatchet/util/serialize-payload';
import { getGrpcErrorCode } from '@hatchet/util/grpc-error';
import { HatchetClient } from '@hatchet/v1';
import type { EventWithMetadata, PushEventOptions } from '@hatchet/core/types';
import { buildBulkPushEventRequest, buildPushEventRequest, createEventsRpc, LogLevel } from './rpc';

export type { EventWithMetadata, PushEventOptions };
export { LogLevel };

// the most log lines one BulkPutLog request carries
const MAX_LOG_BATCH_LINES = 100;

// well under gRPC's default 4 MiB message limit; a larger line still goes out on its own
const MAX_LOG_BATCH_BYTES = 3 * 1024 * 1024;

// lines waiting to be sent; a line that finds the queue full is dropped
const MAX_QUEUED_LOGS = 1000;

export class EventClient {
  config: ClientConfig;
  client: EventsServiceClient;
  retrier: typeof retrier;
  api: HatchetClient['api'];
  tenantId: string;

  logger: Logger;

  private logQueue: Array<{ line: PutLogRequest; bytes: number }> = [];

  // set while lines are being sent; settles once the queue is empty
  private logDrain: Promise<void> | undefined;

  // set once the engine answers BulkPutLog as unimplemented: it predates batching
  private bulkPutLogUnsupported = false;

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
    const namespacedType = applyNamespace(type, this.config.namespace);
    const req = buildPushEventRequest(type, input, options, this.config.namespace);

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

  /**
   * Queues a log line and returns at once. Lines queued while a request is in flight go out
   * together in the next `BulkPutLog` request.
   */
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

    if (this.logQueue.length >= MAX_QUEUED_LOGS) {
      this.logger.warn('log queue is full, dropping log message');
      return;
    }

    const line: PutLogRequest = {
      taskRunExternalId,
      createdAt,
      message: log,
      level: level || LogLevel.INFO,
      taskRetryCount,
      metadata: metadata ? serializePayload(metadata) : '',
    };

    this.logQueue.push({ line, bytes: PutLogRequest.encode(line).finish().length });

    // pushed first, since the drain stops at an empty queue
    this.logDrain ??= this.drainLogs();
  }

  /**
   * Resolves once every queued log line has been sent, or after `timeoutMs`.
   * @param timeoutMs - how long to wait for queued lines to be sent
   */
  async flushLogs(timeoutMs = 5_000): Promise<void> {
    if (!this.logDrain) {
      return;
    }

    let timer: ReturnType<typeof setTimeout> | undefined;

    await Promise.race([
      this.logDrain,
      new Promise<void>((resolve) => {
        timer = setTimeout(resolve, timeoutMs);
      }),
    ]);

    clearTimeout(timer);
  }

  private async drainLogs(): Promise<void> {
    try {
      while (this.logQueue.length > 0) {
        await this.sendLogs(this.logQueue.splice(0, this.fittingLogs()).map((l) => l.line));
      }
    } finally {
      this.logDrain = undefined;
    }
  }

  // always at least one, so an oversized line still goes out on its own
  private fittingLogs(): number {
    let bytes = 0;
    let count = 0;

    while (count < this.logQueue.length && count < MAX_LOG_BATCH_LINES) {
      const next = this.logQueue[count].bytes;
      if (count > 0 && bytes + next > MAX_LOG_BATCH_BYTES) {
        break;
      }
      bytes += next;
      count += 1;
    }

    return count;
  }

  // sends lines as one request, or one request per line to an engine that predates BulkPutLog
  private async sendLogs(lines: PutLogRequest[]): Promise<void> {
    if (!this.bulkPutLogUnsupported) {
      try {
        const res = await this.client.bulkPutLog({ logs: lines });
        if (res.rejectedCount > 0) {
          this.logger.warn(
            `Hatchet rejected ${res.rejectedCount} of ${lines.length} log lines: ${res.rejectedReason}`
          );
        }
        return;
      } catch (e: unknown) {
        if (getGrpcErrorCode(e) !== Status.UNIMPLEMENTED) {
          this.logger.warn(`Could not put logs: ${getErrorMessage(e)}`);
          return;
        }
        // nothing was stored, so the lines go out again below
        this.bulkPutLogUnsupported = true;
      }
    }

    for (const line of lines) {
      try {
        await this.client.putLog(line);
      } catch (e: unknown) {
        this.logger.warn(`Could not put log: ${getErrorMessage(e)}`);
      }
    }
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
