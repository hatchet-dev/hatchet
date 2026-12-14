import { ConcurrencyLimitStrategy, RateLimitDuration } from '@hatchet/protoc/v1/workflows';
import { Conditions } from './conditions';
import { Duration, durationToMs } from './client/duration';
import { InputType, OutputType, UnknownInputType } from './types';
import { Context, DurableContext } from './client/worker/context';
import { EvictionPolicy } from './client/worker/eviction/eviction-policy';
import { WorkerLabelComparator } from '../protoc/v1/shared/trigger';
import type { Priority } from './declaration';

export { ConcurrencyLimitStrategy, WorkerLabelComparator };

/**
 * Options for configuring the concurrency for a task.
 */
export type Concurrency = {
  /**
   * required: the CEL expression to use for concurrency
   *
   * @example
   * ```
   * "input.key" // use the value of the key in the input
   * ```
   */
  expression: string;

  /**
   * (optional) the maximum number of concurrent runs: a fixed number, or a CEL
   * expression over task input computing the max runs for that task's concurrency
   * group. With an expression, a group's effective limit is the value from its most
   * recently created task.
   *
   * default: 1
   *
   * @example
   * ```
   * maxRuns: 5
   * maxRuns: "input.tier == 'premium' ? 10 : 1"
   * ```
   */
  maxRuns?: number | string;

  /**
   * (optional) the strategy to use when the concurrency limit is reached
   *
   * default: CANCEL_IN_PROGRESS
   */
  limitStrategy?: ConcurrencyLimitStrategy;

  /**
   * (required when isTenantScoped) the strategy name; unique per tenant for tenant-scoped
   * strategies
   */
  name?: string;

  /**
   * (optional) when true, the entry defines (or updates in place) a tenant-scoped strategy
   * shared across workflows, keyed by name: every task declaring the same name consumes
   * the same concurrency limit. The position in the concurrency list is the chain order,
   * and chains sharing tenant-scoped strategies must order them consistently.
   */
  isTenantScoped?: boolean;
};

/**
 * @deprecated use Concurrency instead
 */
export type TaskConcurrency = Concurrency;

/**
 * Base type for idempotency configurations.
 */
export type BaseIdempotencyConfig = {
  /**
   * CEL expression to create an idempotency key from input and metadata.
   * @example "input.id" // use the 'id' field from input as the key
   */
  expression: string;
};

/**
 * TTL-based idempotency: prevents duplicate runs within a sliding time window.
 */
export type TTLBasedIdempotencyConfig = BaseIdempotencyConfig & {
  strategy: 'ttl';

  /**
   * How long the idempotency key should live (in milliseconds).
   */
  ttlMs: number;
};

/**
 * Status-based idempotency: keeps the idempotency key alive until the associated run
 * reaches a terminal status. `fallbackTtlMs` caps how long the key can live before it's evicted.
 */
export type StatusBasedIdempotencyConfig = BaseIdempotencyConfig & {
  strategy: 'status';

  /**
   * Fallback time-to-live (in milliseconds): the longest the idempotency key can live
   * before it's evicted, even if the run has not reached a terminal status.
   */
  fallbackTtlMs: number;
};

/**
 * Union of all supported idempotency configurations.
 */
export type IdempotencyConfig = TTLBasedIdempotencyConfig | StatusBasedIdempotencyConfig;

export class NonRetryableError extends Error {
  constructor(message?: string) {
    super(message);
    this.name = 'NonRetryableError';

    Object.setPrototypeOf(this, new.target.prototype);
  }
}

export type RetryAfterOpts = {
  /**
   * The delay before the next attempt, e.g. `'90s'`, `{ minutes: 5 }`, or a number of milliseconds.
   */
  after: Duration;
};

/**
 * Throw from a task to retry it after a delay of its choosing. The retry counts against the task's `retries`.
 */
export class RetryAfterError extends Error {
  readonly afterMs: number;

  constructor(message: string | undefined, opts: RetryAfterOpts) {
    super(message);
    this.name = 'RetryAfterError';
    this.afterMs = Math.max(Math.round(durationToMs(opts.after)), 0);

    Object.setPrototypeOf(this, new.target.prototype);
  }
}

export type TaskFn<
  I extends InputType = UnknownInputType,
  O extends OutputType = void,
  C = Context<I>,
> = (input: I, ctx: C) => O | Promise<O>;

export type DurableTaskFn<
  I extends InputType = UnknownInputType,
  O extends OutputType = void,
> = TaskFn<I, O, DurableContext<I>>;

/**
 * Configures a task as a batch task: concurrent runs are buffered and dispatched together
 * as a single execution once maxSize is reached or maxInterval elapses. While a group has
 * groupMaxRuns batches running, its ready batches stay buffered.
 *
 * Preview: batch tasks are in beta and may change in future releases.
 */
export type BatchTaskConfig = {
  /**
   * Maximum number of items buffered before the batch is flushed. Must be positive.
   */
  maxSize: number;

  /**
   * (optional) maximum time to wait before flushing a partially-filled batch, measured from
   * when its first item was buffered. Defaults to 1s.
   * go duration format (e.g., "1s", "5m", "1h").
   */
  maxInterval?: Duration;

  /**
   * (optional) CEL expression evaluated against each item's input to partition items into
   * independent batches, e.g. "input.group". When unset, all items buffered for the task
   * share a single batch.
   */
  groupKey?: string;

  /**
   * (optional) maximum number of batches per group that can run at once. Defaults to 100.
   * Without groupKey, all runs share one group.
   */
  groupMaxRuns?: number;

  /**
   * (optional) when true, the handler returns a single value that is broadcast as the
   * result to every member of the batch, instead of a Record keyed by batch member id.
   *
   * default: false
   */
  broadcastOutput?: boolean;
};

/**
 * The function signature for a batch task's handler. `input` maps each buffered run's
 * task-run external id (its "batch member id") to that run's input. Unless
 * `batch.broadcastOutput` is set, the handler must return a Record with the exact same
 * key set, mapping each id to that run's output.
 */
export type BatchTaskFn<I extends InputType = UnknownInputType, O extends OutputType = void> = (
  input: Record<string, I>,
  ctx: Context<Record<string, I>>
) => O | Promise<O>;

/**
 * Options for creating a hatchet task which is an atomic unit of work in a workflow.
 * @template I The input type for the task function.
 * @template O The return type of the task function (can be inferred from the return value of fn).
 */
//= TaskFn<I, O>
export type CreateBaseTaskOpts<
  I extends InputType = UnknownInputType,
  O extends OutputType = void,
  C = TaskFn<I, O>,
> = {
  /**
   * The name of the task.
   */
  name: string;

  /**
   * The function to execute when the task runs.
   * @param input The input data for the workflow invocation.
   * @param ctx The execution context for the task.
   * @returns The result of the task execution.
   */
  fn?: C;

  /**
   * @deprecated use executionTimeout instead
   */
  timeout?: Duration;

  /**
   * (optional) execution timeout duration for the task after it starts running
   * go duration format (e.g., "1s", "5m", "1h").
   *
   * default: 60s
   */
  executionTimeout?: Duration;

  /**
   * (optional) schedule timeout for the task (max duration to allow the task to wait in the queue)
   * go duration format (e.g., "1s", "5m", "1h").
   *
   * default: 5m
   */
  scheduleTimeout?: Duration;

  /**
   * (optional) number of retries for the task.
   *
   * default: 0
   */
  retries?: number;

  /**
   * (optional) backoff strategy configuration for retries.
   * - factor: Base of the exponential backoff (base ^ retry count)
   * - maxSeconds: Maximum backoff duration in seconds
   */
  backoff?: {
    factor?: number | undefined;
    maxSeconds?: number | undefined;
  };

  /**
   * (optional) rate limits for the task.
   */
  rateLimits?: {
    units: string | number;
    key?: string;
    staticKey?: string;
    dynamicKey?: string;
    limit?: string | number;
    duration?: RateLimitDuration;
  }[];

  /**
   * (optional) worker labels for task routing and scheduling.
   * Each label can be a simple string/number value or an object with additional configuration:
   * - value: The label value (string or number)
   * - required: Whether the label is required for worker matching
   * - weight: Priority weight for worker selection
   * - comparator: Custom comparison logic for label matching
   */
  desiredWorkerLabels?: Record<
    string,
    {
      value: string | number;
      required?: boolean;
      weight?: number;
      comparator?: WorkerLabelComparator;
    }
  >;

  /**
   * (optional) the concurrency options for the task
   */
  concurrency?: Concurrency | Concurrency[];

  /**
   * (optional) the number of default worker slots this task consumes.
   *
   * A worker has a fixed number of slots (default 100), and a normal task consumes one. Set slotCost
   * higher for a task that needs more memory or CPU, so a worker runs fewer of them at once. A single
   * worker must have that many free slots to run it. Not available on durable tasks.
   *
   * default: 1
   */
  slotCost?: number;

  /** @internal */
  slotRequests?: Record<string, number>;

  /**
   * (optional) the maximum number of times Hatchet will reassign the task to a new worker when the
   * worker running it stops heartbeating or never acknowledges it. Once reached, the task fails
   * instead of being reassigned. Set to 0 to never reassign the task, e.g. if re-running it would
   * be unsafe. Not available on batch, onFailure, or onSuccess tasks.
   *
   * default: the server's default limit, which also caps this value
   */
  maxReassignmentsAllowed?: number;

  /**
   * (optional) task-level scheduling priority that overrides the workflow's default priority
   * for this task. Trigger-time run priority still overrides this value.
   *
   * values: Priority.LOW, Priority.MEDIUM, Priority.HIGH (1, 2, or 3)
   */
  priority?: Priority;

  /**
   * (optional) configures this task as a batch task. Not available on durable tasks.
   * retries is always forced to 0 when batch is set.
   *
   * Preview: batch tasks are in beta and may change in future releases.
   */
  batch?: BatchTaskConfig;
};

export type CreateWorkflowTaskOpts<
  I extends InputType = UnknownInputType,
  O extends OutputType = void,
  C extends TaskFn<I, O> | DurableTaskFn<I, O> = TaskFn<I, O>,
> = CreateBaseTaskOpts<I, O, C> & {
  /**
   * Parent tasks that must complete before this task runs.
   * Used to define the directed acyclic graph (DAG) of the workflow.
   */
  parents?: CreateWorkflowTaskOpts<I, any, any>[];

  /**
   * (optional) the conditions to match before the task is queued
   * all provided conditions must be met (AND logic)
   * use Or() to create a condition that waits for any of the provided conditions to be met (OR logic)
   *
   * @example
   * ```
   * waitFor: [{ sleepFor: 5 }, { eventKey: 'user:update' }] // all conditions must be met
   * ```
   * @example
   * ```
   * waitFor: Or({ eventKey: 'user:update' }, { parent: firstTask }) // any of the conditions must be met
   * ```
   * @example
   * ```
   * waitFor: [{ sleepFor: 5 }, Or({ eventKey: 'user:update' }, { eventKey: 'user:delete' })] // sleep or both user:update or user:delete must be met
   * ```
   */
  waitFor?: Conditions | Conditions[];

  /**
   * (optional) cancel the task if the conditions are met
   * all provided conditions must be met (AND logic)
   * use Or() to create a condition that waits for any of the provided conditions to be met (OR logic)
   *
   * @example
   * ```
   * cancelIf: { eventKey: 'user:update' } // cancel the task if the user:update event is received
   * ```
   * @example
   * ```
   * cancelIf: [{ sleepFor: 5 }, Or({ eventKey: 'user:update' }, { eventKey: 'user:delete' })] // cancel the task if the sleep or both user:update or user:delete are met
   */
  cancelIf?: Conditions | Conditions[];

  /**
   * (optional) skip the task if the conditions are met
   * all provided conditions must be met (AND logic)
   * use Or() to create a condition that waits for any of the provided conditions to be met (OR logic)
   *
   * @example
   * ```
   * skipIf: [{ eventKey: 'user:update' }] // skip the task if the user:update event is received
   * ```
   * @example
   * ```
   * skipIf: [{ sleepFor: 5 }, Or({ eventKey: 'user:update' }, { eventKey: 'user:delete' })] // skip the task if the sleep or both user:update or user:delete are met
   * ```
   * @example
   * ```
   * skipIf: [{ parent: firstTask }] // skip the task if the parent task completes
   * ```
   */
  skipIf?: Conditions | Conditions[];
};

/**
 * Options for creating a hatchet durable task which is an atomic unit of work in a workflow.
 * @template I The input type for the task function.
 * @template O The return type of the task function (can be inferred from the return value of fn).
 */
export type CreateWorkflowDurableTaskOpts<
  I extends InputType = UnknownInputType,
  O extends OutputType = void,
  C extends DurableTaskFn<I, O> = DurableTaskFn<I, O>,
> = Omit<CreateWorkflowTaskOpts<I, O, C>, 'slotCost' | 'batch'> & {
  /**
   * Eviction policy for the durable task. Controls TTL-based eviction and capacity-based eviction.
   * Defaults to the built-in eviction policy when omitted or `undefined`.
   */
  evictionPolicy?: EvictionPolicy;
};

/**
 * Options for configuring the onSuccess task that is invoked when a task succeeds.
 * @template I The input type for the task function.
 * @template O The return type of the task function (can be inferred from the return value of fn).
 */
export type CreateOnSuccessTaskOpts<
  I extends InputType = UnknownInputType,
  O extends OutputType = void,
  C extends TaskFn<I, O> = TaskFn<I, O>,
> = Omit<CreateBaseTaskOpts<I, O, C>, 'name' | 'maxReassignmentsAllowed'>;

/**
 * Options for configuring the onFailure task that is invoked when a task fails.
 * @template I The input type for the task function.
 * @template O The return type of the task function (can be inferred from the return value of fn).
 */
export type CreateOnFailureTaskOpts<
  I extends InputType = UnknownInputType,
  O extends OutputType = void,
  C extends TaskFn<I, O> = TaskFn<I, O>,
> = Omit<CreateBaseTaskOpts<I, O, C>, 'name' | 'maxReassignmentsAllowed'>;
