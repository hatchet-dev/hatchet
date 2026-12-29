import { EventEmitter, on } from 'events';
import { Channel, ClientFactory } from 'nice-grpc';
import { isAbortError } from 'abort-controller-x';
import { getErrorMessage } from '@hatchet/util/errors/hatchet-error';

import { ClientConfig } from '@clients/hatchet-client/client-config';
import { Logger } from '@hatchet/util/logger';
import {
  V1DispatcherClient,
  V1DispatcherDefinition,
  DurableTaskRequest,
  DurableTaskResponse,
  DurableTaskEventLogEntryCompletedResponse,
  DurableTaskErrorType,
  DurableTaskRequestRegisterWorker,
  DurableTaskWorkerStatusRequest,
  DurableTaskAwaitedCompletedEntry,
  DurableTaskReceivedSatisfiedOrder,
  DurableTaskEvictInvocationRequest,
  DurableTaskCompleteMemoRequest,
  DurableEvent,
  RegisterDurableEventResponse,
  ListenForDurableEventRequest,
  DurableTaskMemoRequest,
  DurableTaskTriggerRunsRequest,
  DurableTaskWaitForRequest,
  DurableEventLogEntryRef,
} from '@hatchet/protoc/v1/dispatcher';
import { SleepMatchCondition, UserEventMatchCondition } from '@hatchet/protoc/v1/shared/condition';
import { NonDeterminismError } from '@hatchet/util/errors/non-determinism-error';
import { TaskRunTerminatedError } from '@hatchet/util/errors/task-run-terminated-error';
import { createAbortError } from '@hatchet/util/abort-error';
import { bindAbortSignalHandler } from '@hatchet/util/abort-signal';
import sleep from '@hatchet/util/sleep';
import { classifyListenerFailure } from '@clients/dispatcher/listener-severity';
import {
  DurableTaskEventAck,
  DurableTaskEventLogEntryResult,
  DurableTaskEventMemoAck,
  DurableTaskEventRunAck,
  DurableTaskEventWaitForAck,
  DurableTaskSendEvent,
  MemoEvent,
  RunChildrenEvent,
  WaitForEvent,
} from './durable-events';

export type {
  DurableTaskEventAck,
  DurableTaskEventLogEntryResult,
  DurableTaskEventMemoAck,
  DurableTaskEventRunAck,
  DurableTaskEventWaitForAck,
  DurableTaskRunAckEntryResult,
  DurableTaskSendEvent,
  MemoEvent,
  RunChildrenEvent,
  WaitForEvent,
} from './durable-events';

class TTLMap<K, V> {
  private cache = new Map<K, { value: V; expiresAt: number }>();
  private timer: ReturnType<typeof setInterval>;

  constructor(private ttlMs: number) {
    this.timer = setInterval(() => this.evict(), ttlMs);
  }

  set(key: K, value: V): void {
    this.cache.set(key, { value, expiresAt: Date.now() + this.ttlMs });
  }

  get(key: K): V | undefined {
    return this.cache.get(key)?.value;
  }

  get size(): number {
    return this.cache.size;
  }

  has(key: K): boolean {
    return this.cache.has(key);
  }

  delete(key: K): boolean {
    return this.cache.delete(key);
  }

  keys(): IterableIterator<K> {
    return this.cache.keys();
  }

  pop(key: K): V | undefined {
    const entry = this.cache.get(key);
    if (entry) {
      this.cache.delete(key);
      return entry.value;
    }
    return undefined;
  }

  clear(): void {
    this.cache.clear();
  }

  destroy(): void {
    clearInterval(this.timer);
    this.cache.clear();
  }

  private evict(): void {
    const now = Date.now();
    for (const [key, entry] of this.cache) {
      if (entry.expiresAt <= now) {
        this.cache.delete(key);
      }
    }
  }
}

const DEFAULT_RECONNECT_INTERVAL = 3000;
const EVICTION_ACK_TIMEOUT_MS = 30_000;
const WORKER_STATUS_RESEND_INTERVAL_MS = 5000;
const WORKER_STATUS_RESEND_MIN_PENDING_MS = 2000;
const WORKER_STATUS_MAX_ENTRIES_PER_REQUEST = 10_000;
const RUN_CHILDREN_MAX_CHILDREN_PER_REQUEST = 100;

function eventLogEntryResultFromProto(
  proto: DurableTaskEventLogEntryCompletedResponse
): DurableTaskEventLogEntryResult {
  let payload: Record<string, unknown> | undefined;
  if (!proto.isFailure && proto.payload && proto.payload.length > 0) {
    payload = JSON.parse(new TextDecoder().decode(proto.payload));
  }
  return {
    durableTaskExternalId: proto.ref?.durableTaskExternalId ?? '',
    nodeId: proto.ref?.nodeId ?? 0,
    payload,
    isFailure: proto.isFailure,
    errorMessage: proto.errorMessage,
  };
}

type TaskExternalId = string;
type InvocationCount = number;
type BranchId = number;
type NodeId = number;

type PendingEventAckKey = `${TaskExternalId}:${InvocationCount}`;
type PendingCallbackKey = `${TaskExternalId}:${InvocationCount}:${BranchId}:${NodeId}`;
type PendingEvictionAckKey = `${TaskExternalId}:${InvocationCount}`;
type InvocationKey = `${TaskExternalId}:${InvocationCount}`;

interface OrderedSatisfiedEntryQueue {
  pending: Array<{ key: PendingCallbackKey; result: DurableTaskEventLogEntryResult }>;
  pendingKeys: Set<PendingCallbackKey>;
  delivered: Set<PendingCallbackKey>;
}

function awaitedCompletedEntryFromCallbackKey(
  key: PendingCallbackKey
): DurableTaskAwaitedCompletedEntry {
  const [durableTaskExternalId, invocationCount, branchId, nodeId] = key.split(':');
  return {
    durableTaskExternalId,
    invocationCount: parseInt(invocationCount, 10),
    branchId: parseInt(branchId, 10),
    nodeId: parseInt(nodeId, 10),
  };
}

function ackKey(taskExtId: string, invocationCount: number): PendingEventAckKey {
  return `${taskExtId}:${invocationCount}`;
}
function invocationKey(taskExtId: string, invocationCount: number): InvocationKey {
  return `${taskExtId}:${invocationCount}`;
}
function callbackKey(
  taskExtId: string,
  invocationCount: number,
  branchId: number,
  nodeId: number
): PendingCallbackKey {
  return `${taskExtId}:${invocationCount}:${branchId}:${nodeId}`;
}
function evictionKey(taskExtId: string, invocationCount: number): PendingEvictionAckKey {
  return `${taskExtId}:${invocationCount}`;
}

interface Deferred<T> {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (reason: unknown) => void;
}

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

export class DurableListenerClient {
  config: ClientConfig;
  client: V1DispatcherClient;
  logger: Logger;

  private _workerId: string | undefined;
  private _running = false;
  private _requestQueue: DurableTaskRequest[] = [];
  private _requestNotify: (() => void) | undefined;

  private _pendingEventAcks = new Map<PendingEventAckKey, Deferred<DurableTaskEventAck>>();
  // The engine may have recorded an event whose ack never arrived, so its event log can be
  // ahead of what the task knows about. Recording anything else in that invocation could
  // leave a history that no replay can follow.
  private _invocationsWithUnacknowledgedEvent = new Set<PendingEventAckKey>();
  private _pendingCallbacks = new Map<
    PendingCallbackKey,
    Deferred<DurableTaskEventLogEntryResult>
  >();
  // Satisfied entries held in server delivery order until their waiters can
  // consume them without overtaking an earlier-delivered entry.
  // The TTL only garbage-collects queues for invocations that died
  // without consuming everything; the server stall-evicts long before.
  private _orderedSatisfiedEntries = new TTLMap<InvocationKey, OrderedSatisfiedEntryQueue>(300_000);
  // Reported in worker status requests so that after a reconnect the server resumes ordered
  // delivery where this worker left off instead of waiting for orders it already sent.
  private _highestReceivedSatisfiedOrders = new Map<InvocationKey, number>();
  private _pendingEvictionAcks = new Map<PendingEvictionAckKey, Deferred<void>>();
  private _newlyWaitingKeys = new Set<PendingCallbackKey>();
  private _waitingSince = new Map<PendingCallbackKey, number>();
  private _workerStatusSendScheduled = false;

  private _receiveAbort: AbortController | undefined;
  private _statusInterval: ReturnType<typeof setInterval> | undefined;
  private _startLock: Promise<void> | undefined;
  private _consecutiveFailures = 0;

  onServerEvict: ((durableTaskExternalId: string, invocationCount: number) => void) | undefined;

  constructor(config: ClientConfig, channel: Channel, factory: ClientFactory) {
    this.config = config;
    this.client = factory.create(V1DispatcherDefinition, channel);
    this.logger = config.logger(`DurableListener`, config.log_level);
  }

  get workerId(): string | undefined {
    return this._workerId;
  }

  async start(workerId: string): Promise<void> {
    if (this._startLock) {
      await this._startLock;
      return;
    }
    this._startLock = this._doStart(workerId);
    await this._startLock;
  }

  private async _doStart(workerId: string): Promise<void> {
    if (this._running) return;
    this._workerId = workerId;
    this._running = true;
    this._consecutiveFailures = 0;
    await this._connect();
    this._startStatusPolling();
  }

  async ensureStarted(workerId: string): Promise<void> {
    if (!this._running) {
      await this.start(workerId);
    }
  }

  async stop(): Promise<void> {
    this._running = false;
    this._startLock = undefined;
    if (this._statusInterval) {
      clearInterval(this._statusInterval);
      this._statusInterval = undefined;
    }
    if (this._receiveAbort) {
      this._receiveAbort.abort();
    }
    this._failPendingAcks(new Error('DurableListener stopped'));
    this._orderedSatisfiedEntries.destroy();
  }

  private async _connect(): Promise<void> {
    this.logger.info('durable event listener connecting...');

    this._receiveAbort?.abort();

    const requestsQueuedBeforeConnect = this._requestQueue;
    this._requestQueue = [];
    this._receiveAbort = new AbortController();

    this._enqueueRequest({
      registerWorker: { workerId: this._workerId! } as DurableTaskRequestRegisterWorker,
    });

    this._enqueueFullWorkerStatus();

    this._requestQueue.push(...requestsQueuedBeforeConnect);

    void this._streamLoop();

    this.logger.info('durable event listener connected');
  }

  private async _streamLoop(): Promise<void> {
    while (this._running) {
      try {
        const stream = this.client.durableTask(this._requestIterator(), {
          signal: this._receiveAbort?.signal,
        });

        let receivedResponse = false;
        for await (const response of stream) {
          if (!receivedResponse) {
            receivedResponse = true;
            this._consecutiveFailures = 0;
          }
          this._handleResponse(response);
        }

        if (this._running) {
          this._consecutiveFailures += 1;

          const message = `durable event listener disconnected (EOF), reconnecting in ${DEFAULT_RECONNECT_INTERVAL}ms...`;
          const eofSeverity = classifyListenerFailure(undefined, this._consecutiveFailures);
          if (eofSeverity !== 'silent') {
            this.logger[eofSeverity](message);
          }

          this._failPendingAcks(new Error('durable stream disconnected'));
          await sleep(DEFAULT_RECONNECT_INTERVAL);
          await this._connect();
          return;
        }
      } catch (e: unknown) {
        if (isAbortError(e)) {
          this.logger.debug('durable event listener aborted');
          return;
        }
        this._consecutiveFailures += 1;

        const message = `error in durable event listener: ${getErrorMessage(e)}`;
        const errSeverity = classifyListenerFailure(e, this._consecutiveFailures);
        if (errSeverity !== 'silent') {
          this.logger[errSeverity](message);
        }

        if (this._running) {
          this._failPendingAcks(new Error(`durable stream error: ${getErrorMessage(e)}`));
          await sleep(DEFAULT_RECONNECT_INTERVAL);
          await this._connect();
          return;
        }
      }
    }
  }

  private async *_requestIterator(): AsyncIterable<DurableTaskRequest> {
    const queue = this._requestQueue;
    const { signal } = this._receiveAbort!;

    while (this._running && !signal.aborted) {
      while (queue.length > 0) {
        yield queue.shift()!;
      }

      await new Promise<void>((resolve) => {
        this._requestNotify = resolve;
        signal.addEventListener('abort', () => resolve(), { once: true });
      });
      this._requestNotify = undefined;
    }
  }

  private _enqueueRequest(request: DurableTaskRequest): void {
    this._requestQueue.push(request);
    if (this._requestNotify) {
      this._requestNotify();
    }
  }

  private _startStatusPolling(): void {
    if (this._statusInterval) {
      clearInterval(this._statusInterval);
    }
    this._statusInterval = setInterval(() => {
      this._enqueueWorkerStatusForLongPendingWaiters();
    }, WORKER_STATUS_RESEND_INTERVAL_MS);
  }

  private _registerWaitingKey(key: PendingCallbackKey): void {
    this._waitingSince.set(key, Date.now());
    this._newlyWaitingKeys.add(key);
  }

  // Waiters registered in the same turn of the event loop share one request,
  // instead of each sending its own.
  private _scheduleWorkerStatusSend(): void {
    if (this._workerStatusSendScheduled) return;

    this._workerStatusSendScheduled = true;
    setImmediate(() => this._enqueueWorkerStatusForNewlyWaitingKeys());
  }

  private _enqueueWorkerStatusForNewlyWaitingKeys(): void {
    this._workerStatusSendScheduled = false;
    const keys = [...this._newlyWaitingKeys].filter((key) => this._pendingCallbacks.has(key));
    this._newlyWaitingKeys.clear();
    this._enqueueWorkerStatusFor(keys);
  }

  private _enqueueWorkerStatusForLongPendingWaiters(): void {
    const registeredBefore = Date.now() - WORKER_STATUS_RESEND_MIN_PENDING_MS;
    const keys: PendingCallbackKey[] = [];

    for (const [key, waitingSince] of this._waitingSince) {
      if (!this._pendingCallbacks.has(key)) {
        this._waitingSince.delete(key);
      } else if (waitingSince <= registeredBefore) {
        keys.push(key);
      }
    }

    this._enqueueWorkerStatusFor(keys);
  }

  private _enqueueFullWorkerStatus(): void {
    this._newlyWaitingKeys.clear();
    this._enqueueWorkerStatusFor([...this._pendingCallbacks.keys()]);
  }

  private _enqueueWorkerStatusFor(
    keys: PendingCallbackKey[],
    maxEntriesPerRequest = WORKER_STATUS_MAX_ENTRIES_PER_REQUEST
  ): void {
    if (!this._workerId) return;

    for (let start = 0; start < keys.length; start += maxEntriesPerRequest) {
      const waitingEntries = keys
        .slice(start, start + maxEntriesPerRequest)
        .map(awaitedCompletedEntryFromCallbackKey);
      this._enqueueRequest({
        workerStatus: {
          workerId: this._workerId,
          waitingEntries,
          receivedSatisfiedOrders: this._receivedSatisfiedOrdersFor(waitingEntries),
        } as DurableTaskWorkerStatusRequest,
      });
    }
  }

  private _receivedSatisfiedOrdersFor(
    waitingEntries: DurableTaskAwaitedCompletedEntry[]
  ): DurableTaskReceivedSatisfiedOrder[] {
    const receivedByInvocation = new Map<InvocationKey, DurableTaskReceivedSatisfiedOrder>();

    for (const entry of waitingEntries) {
      const orderKey = invocationKey(entry.durableTaskExternalId, entry.invocationCount);
      const highestReceived = this._highestReceivedSatisfiedOrders.get(orderKey);
      if (highestReceived !== undefined) {
        receivedByInvocation.set(orderKey, {
          durableTaskExternalId: entry.durableTaskExternalId,
          invocationCount: entry.invocationCount,
          highestReceivedSatisfiedOrder: highestReceived,
        });
      }
    }

    return [...receivedByInvocation.values()];
  }

  private _failPendingAcks(exc: Error): void {
    for (const [key, d] of this._pendingEventAcks) {
      this._invocationsWithUnacknowledgedEvent.add(key);
      d.reject(exc);
    }
    this._pendingEventAcks.clear();

    for (const d of this._pendingEvictionAcks.values()) {
      d.reject(exc);
    }
    this._pendingEvictionAcks.clear();
  }

  private _failAllPending(exc: Error): void {
    this._failPendingAcks(exc);

    for (const d of this._pendingCallbacks.values()) {
      d.reject(exc);
    }
    this._pendingCallbacks.clear();
    this._orderedSatisfiedEntries.clear();
    this._highestReceivedSatisfiedOrders.clear();
  }

  private _handleResponse(response: DurableTaskResponse): void {
    if (response.registerWorker) {
      // registration acknowledged
    } else if (response.triggerRunsAck) {
      const ack = response.triggerRunsAck;
      const key = ackKey(ack.durableTaskExternalId, ack.invocationCount);
      const pending = this._pendingEventAcks.get(key);
      if (pending) {
        pending.resolve({
          ackType: 'run',
          invocationCount: ack.invocationCount,
          durableTaskExternalId: ack.durableTaskExternalId,
          runEntries: (ack.runEntries || []).map((e) => ({
            nodeId: e.nodeId,
            branchId: e.branchId,
            workflowRunExternalId: e.workflowRunExternalId,
          })),
        });
        this._pendingEventAcks.delete(key);
      }
    } else if (response.memoAck) {
      const ack = response.memoAck;
      const { ref } = ack;
      const key = ackKey(ref?.durableTaskExternalId ?? '', ref?.invocationCount ?? 0);
      const pending = this._pendingEventAcks.get(key);
      if (pending) {
        pending.resolve({
          ackType: 'memo',
          invocationCount: ref?.invocationCount ?? 0,
          durableTaskExternalId: ref?.durableTaskExternalId ?? '',
          branchId: ref?.branchId ?? 0,
          nodeId: ref?.nodeId ?? 0,
          memoAlreadyExisted: ack.memoAlreadyExisted,
          memoResultPayload: ack.memoResultPayload,
        });
        this._pendingEventAcks.delete(key);
      }
    } else if (response.waitForAck) {
      const ack = response.waitForAck;
      const { ref } = ack;
      const key = ackKey(ref?.durableTaskExternalId ?? '', ref?.invocationCount ?? 0);
      const pending = this._pendingEventAcks.get(key);
      if (pending) {
        pending.resolve({
          ackType: 'waitFor',
          invocationCount: ref?.invocationCount ?? 0,
          durableTaskExternalId: ref?.durableTaskExternalId ?? '',
          branchId: ref?.branchId ?? 0,
          nodeId: ref?.nodeId ?? 0,
        });
        this._pendingEventAcks.delete(key);
      }
    } else if (response.entryCompleted) {
      const completed = response.entryCompleted;
      const { ref } = completed;
      const key = callbackKey(
        ref?.durableTaskExternalId ?? '',
        ref?.invocationCount ?? 0,
        ref?.branchId ?? 0,
        ref?.nodeId ?? 0
      );
      const result = eventLogEntryResultFromProto(completed);
      const orderKey = invocationKey(ref?.durableTaskExternalId ?? '', ref?.invocationCount ?? 0);
      if (completed.satisfiedOrder !== undefined) {
        this._highestReceivedSatisfiedOrders.set(
          orderKey,
          Math.max(
            this._highestReceivedSatisfiedOrders.get(orderKey) ?? 0,
            completed.satisfiedOrder
          )
        );
      }
      const queue: OrderedSatisfiedEntryQueue = this._orderedSatisfiedEntries.get(orderKey) ?? {
        pending: [],
        pendingKeys: new Set(),
        delivered: new Set(),
      };
      if (!queue.delivered.has(key)) {
        queue.delivered.add(key);
        queue.pendingKeys.add(key);
        queue.pending.push({ key, result });
      } else if (!queue.pendingKeys.has(key)) {
        // Re-delivery of a satisfied entry that was already delivered (reconnect,
        // worker-status re-send, or a repeated wait on a node deduped by
        // child key). Its satisfied order was released before anything
        // still queued, so handing it straight to a waiter keeps order.
        const redelivered = this._pendingCallbacks.get(key);
        if (redelivered) {
          this._pendingCallbacks.delete(key);
          redelivered.resolve(result);
        }
      }
      this._orderedSatisfiedEntries.set(orderKey, queue);
      this._deliverOrderedSatisfiedEntries(orderKey);
    } else if (response.evictionAck) {
      const ack = response.evictionAck;
      const key = evictionKey(ack.durableTaskExternalId, ack.invocationCount);
      const pending = this._pendingEvictionAcks.get(key);
      if (pending) {
        pending.resolve();
        this._pendingEvictionAcks.delete(key);
      }
    } else if (response.serverEvict) {
      const evict = response.serverEvict;
      this.logger.info(
        `received server eviction notification for task ${evict.durableTaskExternalId} ` +
          `invocation ${evict.invocationCount}: ${evict.reason}`
      );
      // onServerEvict aborts the run first so waiters settle as aborted
      // (eviction) rather than with cleanup's generic rejection.
      if (this.onServerEvict) {
        this.onServerEvict(evict.durableTaskExternalId, evict.invocationCount);
      }
      this.cleanupTaskState(evict.durableTaskExternalId, evict.invocationCount);
    } else if (response.error) {
      const { error } = response;
      const { ref } = error;
      let exc: Error;

      if (error.errorType === DurableTaskErrorType.DURABLE_TASK_ERROR_TYPE_NONDETERMINISM) {
        exc = new NonDeterminismError(
          ref?.durableTaskExternalId ?? '',
          ref?.invocationCount ?? 0,
          ref?.nodeId ?? 0,
          error.errorMessage
        );
      } else {
        exc = new Error(
          `Unspecified durable task error: ${error.errorMessage} (type: ${error.errorType})`
        );
      }

      const eAckKey = ackKey(ref?.durableTaskExternalId ?? '', ref?.invocationCount ?? 0);
      const pendingAck = this._pendingEventAcks.get(eAckKey);
      if (pendingAck) {
        pendingAck.reject(exc);
        this._pendingEventAcks.delete(eAckKey);
      }

      const eCbKey = callbackKey(
        ref?.durableTaskExternalId ?? '',
        ref?.invocationCount ?? 0,
        ref?.branchId ?? 0,
        ref?.nodeId ?? 0
      );
      const pendingCb = this._pendingCallbacks.get(eCbKey);
      if (pendingCb) {
        pendingCb.reject(exc);
        this._pendingCallbacks.delete(eCbKey);
      }

      const eEvKey = evictionKey(ref?.durableTaskExternalId ?? '', ref?.invocationCount ?? 0);
      const pendingEv = this._pendingEvictionAcks.get(eEvKey);
      if (pendingEv) {
        pendingEv.reject(exc);
        this._pendingEvictionAcks.delete(eEvKey);
      }
    }
  }

  async sendEvent(
    durableTaskExternalId: string,
    invocationCount: number,
    event: RunChildrenEvent
  ): Promise<DurableTaskEventRunAck>;
  async sendEvent(
    durableTaskExternalId: string,
    invocationCount: number,
    event: WaitForEvent
  ): Promise<DurableTaskEventWaitForAck>;
  async sendEvent(
    durableTaskExternalId: string,
    invocationCount: number,
    event: MemoEvent
  ): Promise<DurableTaskEventMemoAck>;
  async sendEvent(
    durableTaskExternalId: string,
    invocationCount: number,
    event: DurableTaskSendEvent
  ): Promise<DurableTaskEventAck> {
    let request: DurableTaskRequest;

    switch (event.kind) {
      case 'runChildren':
        return this._sendRunChildrenEvent(durableTaskExternalId, invocationCount, event);

      case 'waitFor': {
        const waitForReq: DurableTaskWaitForRequest = {
          invocationCount,
          durableTaskExternalId,
          waitForConditions: event.waitForConditions,
          label: event.label,
        };
        request = { waitFor: waitForReq };
        break;
      }

      case 'memo': {
        const memoReq: DurableTaskMemoRequest = {
          invocationCount,
          durableTaskExternalId,
          key: event.memoKey,
          payload: event.payload,
        };
        request = { memo: memoReq };
        break;
      }

      default: {
        const _: never = event;
        throw new Error(`Unknown durable task send event: ${_}`);
      }
    }

    return this._sendRequestAndAwaitAck(durableTaskExternalId, invocationCount, request);
  }

  private async _sendRequestAndAwaitAck(
    durableTaskExternalId: string,
    invocationCount: number,
    request: DurableTaskRequest
  ): Promise<DurableTaskEventAck> {
    const key = ackKey(durableTaskExternalId, invocationCount);
    if (this._invocationsWithUnacknowledgedEvent.has(key)) {
      throw new Error(
        `Cannot record another durable event for task ${durableTaskExternalId} ` +
          `invocation ${invocationCount}, because an earlier one was never acknowledged ` +
          'by the engine. Let the task fail so it can be retried.'
      );
    }

    const d = deferred<DurableTaskEventAck>();
    this._pendingEventAcks.set(key, d);
    this._enqueueRequest(request);
    return d.promise;
  }

  private async _sendRunChildrenEvent(
    durableTaskExternalId: string,
    invocationCount: number,
    event: RunChildrenEvent
  ): Promise<DurableTaskEventRunAck> {
    const runEntries: DurableTaskEventRunAck['runEntries'] = [];

    for (
      let start = 0;
      start < event.triggerOpts.length;
      start += RUN_CHILDREN_MAX_CHILDREN_PER_REQUEST
    ) {
      const triggerRunsReq: DurableTaskTriggerRunsRequest = {
        invocationCount,
        durableTaskExternalId,
        triggerOpts: event.triggerOpts.slice(start, start + RUN_CHILDREN_MAX_CHILDREN_PER_REQUEST),
      };
      const ack = await this._sendRequestAndAwaitAck(durableTaskExternalId, invocationCount, {
        triggerRuns: triggerRunsReq,
      });
      if (ack.ackType !== 'run') {
        throw new Error(`Expected a run ack for a trigger runs request, got ${ack.ackType}`);
      }
      runEntries.push(...ack.runEntries);
    }

    return { ackType: 'run', invocationCount, durableTaskExternalId, runEntries };
  }

  private _deliveriesInProgress = new Set<InvocationKey>();
  private _deliveryRerunRequests = new Set<InvocationKey>();

  // Hands queued satisfied entries to their waiters strictly in delivery order.
  // Stops at the first entry whose waiter has not registered yet:
  // releasing a later entry first would resume its coroutine ahead of
  // the recorded order and diverge the re-emitted event sequence.
  private _deliverOrderedSatisfiedEntries(orderKey: InvocationKey): void {
    if (this._deliveriesInProgress.has(orderKey)) {
      this._deliveryRerunRequests.add(orderKey);
      return;
    }
    this._deliveriesInProgress.add(orderKey);
    void this._deliverOrderedSatisfiedEntriesLoop(orderKey).finally(() => {
      this._deliveriesInProgress.delete(orderKey);
      if (this._deliveryRerunRequests.delete(orderKey)) {
        this._deliverOrderedSatisfiedEntries(orderKey);
      }
    });
  }

  private async _deliverOrderedSatisfiedEntriesLoop(orderKey: InvocationKey): Promise<void> {
    let released = false;
    while (true) {
      if (released) {
        // A macrotask boundary between releases lets the just-resumed waiter
        // run to its next suspension point (emitting its next durable event)
        // before the following satisfied entry is released. Resolving several
        // deferreds back-to-back would instead resume them in the order their
        // continuations happened to be attached, not in release order.
        await new Promise<void>((resolve) => {
          setImmediate(resolve);
        });
      }

      const queue = this._orderedSatisfiedEntries.get(orderKey);
      if (!queue || queue.pending.length === 0) return;

      const [head] = queue.pending;
      const waiter = this._pendingCallbacks.get(head.key);
      if (!waiter) return;

      queue.pending.shift();
      queue.pendingKeys.delete(head.key);
      this._pendingCallbacks.delete(head.key);
      waiter.resolve(head.result);
      released = true;
    }
  }

  // A memo's value arrives in its ack and its satisfied entry is never awaited,
  // but the server still delivers that entry on replay, in recorded
  // order. Register a waiter that nothing blocks on so delivery can hand the
  // entry through instead of stalling the queue at it forever.
  consumeCallbackWithoutBlocking(
    durableTaskExternalId: string,
    invocationCount: number,
    branchId: number,
    nodeId: number
  ): void {
    const key = callbackKey(durableTaskExternalId, invocationCount, branchId, nodeId);
    if (this._pendingCallbacks.has(key)) return;

    const d = deferred<DurableTaskEventLogEntryResult>();
    d.promise.catch(() => {});
    this._pendingCallbacks.set(key, d);
    this._registerWaitingKey(key);
    this._deliverOrderedSatisfiedEntries(invocationKey(durableTaskExternalId, invocationCount));
  }

  async waitForCallback(
    durableTaskExternalId: string,
    invocationCount: number,
    branchId: number,
    nodeId: number,
    opts?: { signal?: AbortSignal }
  ): Promise<DurableTaskEventLogEntryResult> {
    const signal = opts?.signal;
    if (signal?.aborted) {
      return Promise.reject(createAbortError('Operation cancelled by AbortSignal'));
    }

    const key = callbackKey(durableTaskExternalId, invocationCount, branchId, nodeId);

    let d = this._pendingCallbacks.get(key);
    if (!d) {
      d = deferred<DurableTaskEventLogEntryResult>();
      // A deferred can outlive its waiters (eviction aborts the caller while
      // the entry stays registered); a later cleanupTaskState rejection must
      // not crash the process as an unhandled rejection.
      d.promise.catch(() => {});
      this._pendingCallbacks.set(key, d);
      this._registerWaitingKey(key);
      this._deliverOrderedSatisfiedEntries(invocationKey(durableTaskExternalId, invocationCount));
      if (this._pendingCallbacks.has(key)) {
        this._scheduleWorkerStatusSend();
      }
    }

    if (!signal) {
      return d.promise;
    }

    return new Promise<DurableTaskEventLogEntryResult>((resolve, reject) => {
      let settled = false;

      const onAbort = () => {
        if (settled) return;
        settled = true;
        reject(createAbortError('Operation cancelled by AbortSignal'));
      };

      bindAbortSignalHandler(signal, onAbort);

      d.promise.then(
        (value) => {
          if (settled) return;
          settled = true;
          signal.removeEventListener('abort', onAbort);
          resolve(value);
        },
        (err) => {
          if (settled) return;
          settled = true;
          signal.removeEventListener('abort', onAbort);
          reject(err);
        }
      );
    });
  }

  cleanupTaskState(durableTaskExternalId: string, invocationCount: number): void {
    // Rejecting with TaskRunTerminatedError marks any coroutine still blocked
    // on this invocation's state as evicted rather than failed, matching
    // Python's future cancellation on cleanup.
    const evicted = () => new TaskRunTerminatedError('evicted', 'task state cleaned up');

    for (const [k, d] of this._pendingCallbacks) {
      const parts = k.split(':');
      if (parts[0] === durableTaskExternalId && parseInt(parts[1], 10) <= invocationCount) {
        d.reject(evicted());
        this._pendingCallbacks.delete(k);
      }
    }

    for (const [k, d] of this._pendingEventAcks) {
      const parts = k.split(':');
      if (parts[0] === durableTaskExternalId && parseInt(parts[1], 10) <= invocationCount) {
        d.reject(evicted());
        this._pendingEventAcks.delete(k);
      }
    }

    for (const k of this._invocationsWithUnacknowledgedEvent) {
      const parts = k.split(':');
      if (parts[0] === durableTaskExternalId && parseInt(parts[1], 10) <= invocationCount) {
        this._invocationsWithUnacknowledgedEvent.delete(k);
      }
    }

    for (const k of this._orderedSatisfiedEntries.keys()) {
      const parts = k.split(':');
      if (parts[0] === durableTaskExternalId && parseInt(parts[1], 10) <= invocationCount) {
        this._orderedSatisfiedEntries.delete(k);
      }
    }

    for (const k of this._highestReceivedSatisfiedOrders.keys()) {
      const parts = k.split(':');
      if (parts[0] === durableTaskExternalId && parseInt(parts[1], 10) <= invocationCount) {
        this._highestReceivedSatisfiedOrders.delete(k);
      }
    }
  }

  async sendEvictInvocation(
    durableTaskExternalId: string,
    invocationCount: number,
    reason?: string
  ): Promise<void> {
    const key = evictionKey(durableTaskExternalId, invocationCount);
    const pending = this._pendingEvictionAcks.get(key);
    if (pending) {
      return pending.promise;
    }

    const d = deferred<void>();
    this._pendingEvictionAcks.set(key, d);

    const req: DurableTaskEvictInvocationRequest = {
      invocationCount,
      durableTaskExternalId,
      reason,
    };

    this._enqueueRequest({ evictInvocation: req });

    const timeout = setTimeout(() => {
      d.reject(
        new Error(
          `Eviction ack timed out after ${EVICTION_ACK_TIMEOUT_MS}ms for task ${durableTaskExternalId} invocation ${invocationCount}`
        )
      );
    }, EVICTION_ACK_TIMEOUT_MS);

    try {
      await d.promise;
    } finally {
      clearTimeout(timeout);
      if (this._pendingEvictionAcks.get(key) === d) {
        this._pendingEvictionAcks.delete(key);
      }
    }
  }

  async sendMemoCompletedNotification(
    durableTaskExternalId: string,
    nodeId: number,
    branchId: number,
    invocationCount: number,
    memoKey: Uint8Array,
    memoResultPayload?: Uint8Array
  ): Promise<void> {
    const ref: DurableEventLogEntryRef = {
      durableTaskExternalId,
      invocationCount,
      branchId,
      nodeId,
    };

    const req: DurableTaskCompleteMemoRequest = {
      ref,
      payload: memoResultPayload ?? new Uint8Array(),
      memoKey,
    };

    this._enqueueRequest({ completeMemo: req });
  }

  /**
   * @deprecated Legacy backward-compat: uses the old unary RegisterDurableEvent RPC.
   */
  async registerDurableEvent(request: {
    taskId: string;
    signalKey: string;
    sleepConditions: Array<SleepMatchCondition>;
    userEventConditions: Array<UserEventMatchCondition>;
  }): Promise<RegisterDurableEventResponse> {
    return this.client.registerDurableEvent({
      taskId: request.taskId,
      signalKey: request.signalKey,
      conditions: {
        sleepConditions: request.sleepConditions,
        userEventConditions: request.userEventConditions,
      },
    });
  }

  /**
   * @deprecated Legacy backward-compat: uses the old streaming ListenForDurableEvent RPC.
   */
  subscribe(request: { taskId: string; signalKey: string }): LegacyDurableEventStreamable {
    if (!this._legacyPooledListener) {
      this._legacyPooledListener = new LegacyPooledListener(this);
    }
    return this._legacyPooledListener.subscribe(request);
  }

  /**
   * @deprecated Legacy backward-compat: subscribes and waits for a single result.
   */
  async result(
    request: { taskId: string; signalKey: string },
    opts?: { signal?: AbortSignal }
  ): Promise<DurableEvent> {
    const subscriber = this.subscribe(request);
    return subscriber.get({ signal: opts?.signal });
  }

  private _legacyPooledListener: LegacyPooledListener | undefined;
}

/**
 * @deprecated Legacy support for the old streaming ListenForDurableEvent RPC.
 */
export class LegacyDurableEventStreamable {
  responseEmitter = new EventEmitter();
  private _onCleanup: () => void;

  constructor(onCleanup: () => void) {
    this._onCleanup = onCleanup;
  }

  async get(opts?: { signal?: AbortSignal }): Promise<DurableEvent> {
    const signal = opts?.signal;

    return new Promise((resolve, reject) => {
      let cleanedUp = false;

      const cleanup = () => {
        if (cleanedUp) return;
        cleanedUp = true;
        this.responseEmitter.removeListener('response', onResponse);
        if (signal) {
          signal.removeEventListener('abort', onAbort);
        }
        this._onCleanup();
      };

      const onResponse = (event: DurableEvent) => {
        cleanup();
        resolve(event);
      };

      const onAbort = () => {
        cleanup();
        reject(createAbortError('Operation cancelled by AbortSignal'));
      };

      if (signal?.aborted) {
        onAbort();
        return;
      }

      this.responseEmitter.once('response', onResponse);
      if (signal) {
        bindAbortSignalHandler(signal, onAbort);
      }
    });
  }
}

/**
 * @deprecated Legacy pooled listener for old ListenForDurableEvent streaming RPC.
 */
class LegacyPooledListener {
  private client: DurableListenerClient;
  private requestEmitter = new EventEmitter();
  private signal = new AbortController();
  private listener: AsyncIterable<DurableEvent> | undefined;
  private subscribers: Record<string, LegacyDurableEventStreamable> = {};
  private taskSignalKeyToSubscriptionIds: Record<string, string[]> = {};
  private subscriptionCounter = 0;
  private currRequester = 0;

  constructor(client: DurableListenerClient) {
    this.client = client;
    this.init();
  }

  private async init(retries = 0) {
    const MAX_RETRY_INTERVAL = 5000;
    const BASE_RETRY_INTERVAL = 100;
    const MAX_RETRY_COUNT = 5;

    if (retries > 0) {
      const backoffTime = Math.min(BASE_RETRY_INTERVAL * 2 ** (retries - 1), MAX_RETRY_INTERVAL);
      await sleep(backoffTime);
    }

    if (retries > MAX_RETRY_COUNT) return;

    try {
      this.signal = new AbortController();
      this.currRequester++;

      this.listener = this.client.client.listenForDurableEvent(this.request(), {
        signal: this.signal.signal,
      });

      for await (const event of this.listener) {
        const subscriptionKey = `${event.taskId}|${event.signalKey}`;
        const subscriptionIds = this.taskSignalKeyToSubscriptionIds[subscriptionKey] || [];
        for (const subId of subscriptionIds) {
          const emitter = this.subscribers[subId];
          if (emitter) {
            emitter.responseEmitter.emit('response', event);
            this.cleanupSubscription(subId);
          }
        }
      }
    } catch (e: unknown) {
      if (isAbortError(e)) return;
    } finally {
      if (Object.keys(this.subscribers).length > 0) {
        this.init(retries + 1);
      }
    }
  }

  private cleanupSubscription(subscriptionId: string) {
    const emitter = this.subscribers[subscriptionId];
    if (!emitter) return;
    const key = Object.entries(this.taskSignalKeyToSubscriptionIds).find(([, ids]) =>
      ids.includes(subscriptionId)
    )?.[0];
    delete this.subscribers[subscriptionId];
    if (key && this.taskSignalKeyToSubscriptionIds[key]) {
      this.taskSignalKeyToSubscriptionIds[key] = this.taskSignalKeyToSubscriptionIds[key].filter(
        (id) => id !== subscriptionId
      );
      if (this.taskSignalKeyToSubscriptionIds[key].length === 0) {
        delete this.taskSignalKeyToSubscriptionIds[key];
      }
    }
  }

  subscribe(request: { taskId: string; signalKey: string }): LegacyDurableEventStreamable {
    const subscriptionId = (this.subscriptionCounter++).toString();
    const subscriber = new LegacyDurableEventStreamable(() =>
      this.cleanupSubscription(subscriptionId)
    );
    this.subscribers[subscriptionId] = subscriber;

    const key = `${request.taskId}|${request.signalKey}`;
    if (!this.taskSignalKeyToSubscriptionIds[key]) {
      this.taskSignalKeyToSubscriptionIds[key] = [];
    }
    this.taskSignalKeyToSubscriptionIds[key].push(subscriptionId);
    this.requestEmitter.emit('subscribe', request);
    return subscriber;
  }

  private async *request(): AsyncIterable<ListenForDurableEventRequest> {
    const { currRequester } = this;
    const existing = new Set<string>();

    for (const key in this.taskSignalKeyToSubscriptionIds) {
      if (this.taskSignalKeyToSubscriptionIds[key].length > 0) {
        const [taskId, signalKey] = key.split('|');
        existing.add(key);
        yield { taskId, signalKey };
      }
    }

    for await (const e of on(this.requestEmitter, 'subscribe')) {
      if (currRequester !== this.currRequester) break;
      const request = e[0] as ListenForDurableEventRequest;
      const key = `${request.taskId}|${request.signalKey}`;
      if (!existing.has(key)) {
        existing.add(key);
        yield request;
      }
    }
  }
}
