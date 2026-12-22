/**
 * `Runnables` in the Hatchet TypeScript SDK are things that can be run, namely tasks and workflows. The two main types of runnables you'll encounter are:
 *
 * - `WorkflowDeclaration`, returned by `hatchet.workflow(...)`, which lets you define tasks and call `run()`, `schedule()`, `cron()`, etc.
 * - `TaskWorkflowDeclaration`, returned by `hatchet.task(...)`, which is a single standalone task that exposes the same execution helpers as a workflow.
 * @module Runnables
 */

import WorkflowRunRef from '@hatchet/util/workflow-run-ref';
import HatchetError from '@util/errors/hatchet-error';
import {
  CronWorkflows,
  ScheduledWorkflows,
  V1CreateFilterRequest,
} from '@hatchet/clients/rest/generated/data-contracts';
import * as z from 'zod/v4';
import { throwIfAborted } from '@hatchet/util/abort-error';
import { serializePayload } from '@hatchet/util/serialize-payload';
import { IHatchetClient } from './client/client.interface';
import {
  CreateWorkflowTaskOpts,
  CreateOnFailureTaskOpts,
  TaskFn,
  CreateWorkflowDurableTaskOpts,
  CreateBaseTaskOpts,
  CreateOnSuccessTaskOpts,
  Concurrency,
  DurableTaskFn,
  WorkerLabelComparator,
  IdempotencyConfig,
  BatchTaskConfig,
  BatchTaskFn,
} from './task';
import { Duration } from './client/duration';
import { MetricsClient } from './client/features/metrics';
import type { PauseWorkflowOpts } from './client/features/workflows';
import { InputType, OutputType, UnknownInputType, JsonObject, Resolved } from './types';
import { Context, DurableContext } from './client/worker/context';
import { parentRunContextManager } from './parent-run-context-vars';
import { EvictionPolicy } from './client/worker/eviction/eviction-policy';
import type { FunctionTool } from '@openai/agents';
import type { SdkMcpToolDefinition } from '@anthropic-ai/claude-agent-sdk';
import type { OpenAIToolFuncT } from '@hatchet/v1/agent/openai';
import type { ClaudeToolFuncT } from '@hatchet/v1/agent/claude';
import type { PayloadEncryptor } from './encryption';
import { isEmptyPayload, type EncryptedPayloadEnvelope } from './encrypted-payload';

const UNBOUND_ERR = new Error('workflow unbound to hatchet client, hint: use client.run instead');

export enum Priority {
  LOW = 1,
  MEDIUM = 2,
  HIGH = 3,
}
type AgentSdk = 'claude' | 'openai';

type AgentSdkFuncMap = {
  claude: ClaudeToolFuncT;
  openai: OpenAIToolFuncT;
};

type Tail<T extends any[]> = T extends [any, ...infer R] ? R : never;

/**
 * Additional metadata that can be attached to a workflow run.
 */
type AdditionalMetadata = Record<string, string>;

/**
 * Options for running a workflow.
 * @hidden
 */
export type RunOpts = {
  /**
   * (optional) additional metadata to attach to the workflow run.
   */
  additionalMetadata?: AdditionalMetadata;

  /**
   * (optional) the priority for the workflow run.
   *
   * values: Priority.LOW, Priority.MEDIUM, Priority.HIGH (1, 2, or 3 )
   */
  priority?: Priority;

  /**
   * (optional) if the task run should be run on the same worker.
   * only used if spawned from within a parent task.
   */
  sticky?: boolean;

  /**
   * (optional) the child key for the workflow run.
   * only used if spawned from within a parent task.
   */
  childKey?: string;

  /**
   * (optional) when running multiple workflows (array input), if true, return
   * exceptions in the result array instead of throwing. Successes are outputs,
   * failures are Error instances.
   */
  returnExceptions?: boolean;

  /**
   * (optional) desired worker labels for routing the workflow run to specific workers.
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
};

export type RunManyOpt<I extends InputType = UnknownInputType> = {
  input: I;
  opts?: RunOpts;
};

/**
 * Helper type to safely extract output types from task results
 * @hidden
 */
export type TaskOutput<O, Key extends string, Fallback> =
  O extends Record<Key, infer Value> ? (Value extends OutputType ? Value : Fallback) : Fallback;

/**
 * Extracts a property from an object type based on task name, or falls back to inferred type
 * @hidden
 */
export type TaskOutputType<
  O,
  TaskName extends string,
  InferredType extends OutputType,
> = TaskName extends keyof O
  ? O[TaskName] extends OutputType
    ? O[TaskName]
    : InferredType
  : InferredType;

type DefaultFilter = Omit<V1CreateFilterRequest, 'workflowId'>;

/**
 * Sticky strategy for workflow scheduling.
 *
 * Prefer using `StickyStrategy.SOFT` / `StickyStrategy.HARD` (v1, non-protobuf).
 * For backwards compatibility, the workflow/task `sticky` field also accepts legacy
 * protobuf enum values (`0`/`1`) and strings (`'SOFT'`/`'HARD'`).
 * @internal
 */
export const StickyStrategy = {
  SOFT: 'soft',
  HARD: 'hard',
} as const;

export type StickyStrategy = (typeof StickyStrategy)[keyof typeof StickyStrategy];

export type StickyStrategyInput = StickyStrategy | 'SOFT' | 'HARD' | 0 | 1;
export type CreateBaseWorkflowOpts = {
  /**
   * The name of the workflow.
   */
  name: string;
  /**
   * (optional) description of the workflow.
   */
  description?: string;
  /**
   * (optional) version of the workflow.
   */
  version?: string;
  /**
   * (optional) sticky strategy for the workflow.
   */
  sticky?: StickyStrategyInput;

  /**
   * (optional) on config for the workflow.
   * @alias for onCrons and onEvents
   */
  on?: {
    cron?: string | string[];
    event?: string | string[];
  };

  /**
   * (optional) cron config for the workflow.
   */
  onCrons?: string[];

  /**
   * (optional) event config for the workflow.
   */
  onEvents?: string[];

  /**
   * (optional) concurrency config for the workflow.
   */
  concurrency?: Concurrency | Concurrency[];

  /**
   * (optional) the priority for the workflow.
   * values: Priority.LOW, Priority.MEDIUM, Priority.HIGH (1, 2, or 3 )
   */
  defaultPriority?: Priority;

  defaultFilters?: DefaultFilter[];

  /**
   * (optional) Zod schema for the workflow input.
   * When provided, a JSON Schema is generated and sent to the Hatchet backend, which
   * can be used on the dashboard for autocomplete.
   */
  inputValidator?: z.ZodType<any>;

  /**
   * (optional) idempotency configuration for the workflow.
   * Prevents more than one run from occurring for a given key within the TTL window.
   */
  idempotency?: IdempotencyConfig;

  /**
   * (optional) whether to encrypt the inputs and outputs of this workflow with the client's `payload_encryptor`
   * before sending them to Hatchet. Expressions evaluated by the engine (concurrency keys, idempotency keys,
   * conditions, and filters) cannot reference the input, payload, or parent outputs of an encrypted workflow.
   */
  encryptPayloads?: boolean;
};

export type CreateTaskWorkflowOpts<
  I extends InputType = UnknownInputType,
  O extends OutputType = void,
> = CreateBaseWorkflowOpts & CreateBaseTaskOpts<I, O, TaskFn<I, O>>;

/**
 * Options for creating a batch task workflow. Batch tasks buffer concurrent runs and
 * dispatch them together as a single execution; fn receives a Record keyed by each
 * buffered run's task-run external id.
 *
 * Preview: batch tasks are in beta and may change in future releases.
 */
export type CreateBatchTaskWorkflowOpts<
  I extends InputType = UnknownInputType,
  O extends OutputType = void,
> = CreateBaseWorkflowOpts &
  Omit<CreateBaseTaskOpts<I, O, BatchTaskFn<I, O>>, 'maxReassignmentsAllowed'> & {
    batch: BatchTaskConfig;
  };

export type CreateDurableTaskWorkflowOpts<
  I extends InputType = UnknownInputType,
  O extends OutputType = void,
> = CreateBaseWorkflowOpts &
  CreateBaseTaskOpts<I, O, DurableTaskFn<I, O>> & {
    evictionPolicy?: EvictionPolicy;
  };

/**
 * Options for creating a new workflow.
 * @hidden
 */
export type CreateWorkflowOpts = CreateBaseWorkflowOpts & {
  /**
   * (optional) default configuration for all tasks in the workflow.
   */
  taskDefaults?: TaskDefaults;
};

/**
 * Default configuration for all tasks in the workflow.
 * Can be overridden by task-specific options.
 * @hidden
 */
export type TaskDefaults = {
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
  retries?: CreateWorkflowTaskOpts<any, any>['retries'];

  /**
   * (optional) backoff strategy configuration for retries.
   * - factor: Base of the exponential backoff (base ^ retry count)
   * - maxSeconds: Maximum backoff duration in seconds
   */
  backoff?: CreateWorkflowTaskOpts<any, any>['backoff'];

  /**
   * (optional) rate limits for the task.
   */
  rateLimits?: CreateWorkflowTaskOpts<any, any>['rateLimits'];

  /**
   * (optional) worker labels for task routing and scheduling.
   * Each label can be a simple string/number value or an object with additional configuration:
   * - value: The label value (string or number)
   * - required: Whether the label is required for worker matching
   * - weight: Priority weight for worker selection
   * - comparator: Custom comparison logic for label matching
   */
  workerLabels?: CreateWorkflowTaskOpts<any, any>['desiredWorkerLabels'];

  /**
   * (optional) the concurrency options for the task, processed in array order. Entries
   * may be workflow-scoped strategies or tenant-scoped entries (`isTenantScoped`)
   * strategies, whose definitions are upserted as part of workflow registration.
   */
  concurrency?: Concurrency | Concurrency[];
};

/**
 * Internal definition of a workflow and its tasks.
 * @hidden
 */
export type WorkflowDefinition = CreateWorkflowOpts & {
  /**
   * The tasks that make up this workflow.
   */
  _tasks: CreateWorkflowTaskOpts<any, any>[];

  /**
   * The durable tasks that make up this workflow.
   */
  _durableTasks: CreateWorkflowDurableTaskOpts<any, any>[];

  /**
   * (optional) onFailure handler for the workflow.
   * Invoked when any task in the workflow fails.
   * @param ctx The context of the workflow.
   */
  onFailure?: TaskFn<any, any> | CreateOnFailureTaskOpts<any, any>;

  /**
   * (optional) onSuccess handler for the workflow.
   * Invoked when all tasks in the workflow complete successfully.
   * @param ctx The context of the workflow.
   */
  onSuccess?: TaskFn<any, any> | CreateOnSuccessTaskOpts<any, any>;
};

/**
 * Represents a workflow that can be executed by Hatchet.
 * @template I The input type for the workflow.
 * @template O The return type of the workflow.
 * @internal
 */
export class BaseWorkflowDeclaration<
  I extends InputType = UnknownInputType,
  O extends OutputType = void,
> {
  /**
   * The Hatchet client instance used to execute the workflow.
   * @internal
   */
  client: IHatchetClient | undefined;

  /**
   * The internal workflow definition.
   * @internal
   */
  definition: WorkflowDefinition;

  /**
   * The client's `payload_encryptor` if the workflow sets `encryptPayloads`.
   * @internal
   */
  payloadEncryptor: PayloadEncryptor | undefined;

  /**
   * Creates a new workflow instance.
   * @param options The options for creating the workflow.
   * @param client Optional Hatchet client instance.
   * @internal
   */
  constructor(options: CreateWorkflowOpts, client?: IHatchetClient) {
    if (options.encryptPayloads && client && !client.config?.payload_encryptor) {
      throw new HatchetError(
        `\`${options.name}\` sets \`encryptPayloads: true\`, but no \`payload_encryptor\` is set on the client config.`
      );
    }

    this.definition = {
      ...options,
      _tasks: [],
      _durableTasks: [],
    };

    this.client = client;
    this.payloadEncryptor = options.encryptPayloads ? client?.config?.payload_encryptor : undefined;
  }

  /**
   * @internal
   */
  async encryptInputIfEnabled(
    input: I,
    triggeringClientPayloadEncryptor?: PayloadEncryptor
  ): Promise<I | EncryptedPayloadEnvelope> {
    if (!this.definition.encryptPayloads || isEmptyPayload(input)) {
      return input;
    }

    // A declaration created without a client (e.g. through `declarations()`) has no encryptor of its own.
    const payloadEncryptor = this.payloadEncryptor ?? triggeringClientPayloadEncryptor;

    if (!payloadEncryptor) {
      throw new Error(
        `\`${this.name}\` sets \`encryptPayloads: true\`, but no \`payload_encryptor\` is set on the client config.`
      );
    }

    return payloadEncryptor.encryptInput(serializePayload(input));
  }

  /**
   * Synchronously trigger a workflow run without waiting for it to complete. This method is useful for starting a workflow run and immediately returning a reference to the run without blocking while the workflow runs.
   * @param input The input data for the workflow.
   * @param options Optional configuration for this workflow run.
   * @returns A WorkflowRunRef containing the run ID and methods to get results and interact with the run.
   * @throws Error if the workflow is not bound to a Hatchet client.
   */
  async runNoWait(
    input: I,
    options?: RunOpts,
    _standaloneTaskName?: string
  ): Promise<WorkflowRunRef<O>>;
  async runNoWait(
    input: I[],
    options?: RunOpts,
    _standaloneTaskName?: string
  ): Promise<WorkflowRunRef<O>[]>;
  async runNoWait(
    input: I | I[],
    options?: RunOpts,
    _standaloneTaskName?: string
  ): Promise<WorkflowRunRef<O> | WorkflowRunRef<O>[]> {
    if (!this.client) {
      throw UNBOUND_ERR;
    }

    const parentRunContext = parentRunContextManager.getContext();

    if (!parentRunContext && (options?.childKey || options?.sticky)) {
      this.client.admin.logger.warn(
        'ignoring childKey or sticky because run is not being spawned from a parent task'
      );
    }

    const inheritedSignal = parentRunContext?.signal;

    // Precheck: if we're being called from a cancelled parent task, do not enqueue more work.
    // The signal is inherited from the parent task's `ctx.abortController.signal`.
    throwIfAborted(inheritedSignal, {
      isTrigger: true,
      context: parentRunContext?.parentTaskRunExternalId
        ? `task run ${parentRunContext.parentTaskRunExternalId}`
        : undefined,
      warn: (message) => this.client!.admin.logger.warn(message),
    });

    // Snapshot childIndex before incrementing (shared with Context.spawnIndex)
    // via parentRunContextManager so both spawning APIs produce unique indices.
    const baseChildIndex = parentRunContext?.childIndex;
    const inputCount = Array.isArray(input) ? input.length : 1;
    parentRunContextManager.incrementChildIndex(inputCount);

    const runOpts = {
      ...(options ?? {}),
      parentId: parentRunContext?.parentId,
      parentTaskRunExternalId: parentRunContext?.parentTaskRunExternalId,
      childIndex: baseChildIndex,
      sticky: options?.sticky ? parentRunContext?.desiredWorkerId : undefined,
      childKey: options?.childKey,
    };

    if (Array.isArray(input)) {
      let resp: WorkflowRunRef<O>[] = [];
      for (let i = 0; i < input.length; i += 500) {
        const batch = input.slice(i, i + 500);
        const batchResp = await this.client.admin.runWorkflows<I | EncryptedPayloadEnvelope, O>(
          await Promise.all(
            batch.map(async (inp, batchIdx) => ({
              workflowName: this.definition.name,
              input: await this.encryptInputIfEnabled(inp),
              options: {
                ...runOpts,
                childIndex: (baseChildIndex ?? 0) + i + batchIdx,
              },
            }))
          )
        );
        resp = resp.concat(batchResp);
      }

      const res: WorkflowRunRef<O>[] = [];
      resp.forEach((ref, index) => {
        const wf = input[index].workflow;
        if (wf instanceof TaskWorkflowDeclaration) {
          ref._standaloneTaskName = wf._standalone_task_name;
        }
        if (_standaloneTaskName) {
          ref._standaloneTaskName = _standaloneTaskName;
        }
        // Ensure result subscriptions inherit cancellation if no signal is provided explicitly.

        ref.defaultSignal = inheritedSignal;
        res.push(ref);
      });
      return res;
    }

    const res = await this.client.admin.runWorkflow<I | EncryptedPayloadEnvelope, O>(
      this.definition.name,
      await this.encryptInputIfEnabled(input),
      runOpts
    );

    if (_standaloneTaskName) {
      res._standaloneTaskName = _standaloneTaskName;
    }

    res.defaultSignal = inheritedSignal;
    return res;
  }

  /**
   * Synchronously trigger multiple workflow runs without waiting for completion.
   * @param runs A list of run requests containing input and per-run options.
   * @returns WorkflowRunRef values in the same order as input runs.
   * @throws Error if the workflow is not bound to a Hatchet client.
   */
  async runManyNoWait(
    runs: RunManyOpt<I>[],
    _standaloneTaskName?: string
  ): Promise<WorkflowRunRef<O>[]> {
    if (!this.client) {
      throw UNBOUND_ERR;
    }

    const parentRunContext = parentRunContextManager.getContext();

    const hasChildKeyOrSticky = runs.some((run) => run.opts?.childKey || run.opts?.sticky);

    if (!parentRunContext && hasChildKeyOrSticky) {
      this.client.admin.logger.warn(
        'ignoring childKey or sticky because run is not being spawned from a parent task'
      );
    }

    const inheritedSignal = parentRunContext?.signal;

    throwIfAborted(inheritedSignal, {
      isTrigger: true,
      context: parentRunContext?.parentTaskRunExternalId
        ? `task run ${parentRunContext.parentTaskRunExternalId}`
        : undefined,
      warn: (message) => this.client!.admin.logger.warn(message),
    });

    const baseOpts = {
      parentId: parentRunContext?.parentId,
      parentTaskRunExternalId: parentRunContext?.parentTaskRunExternalId,
      childIndex: parentRunContext?.childIndex,
    };

    parentRunContextManager.incrementChildIndex(runs.length);

    let resp: WorkflowRunRef<O>[] = [];
    for (let i = 0; i < runs.length; i += 500) {
      const batch = runs.slice(i, i + 500);
      const batchResp = await this.client.admin.runWorkflows<I | EncryptedPayloadEnvelope, O>(
        await Promise.all(
          batch.map(async (run, batchIndex) => {
            const { sticky, ...restOpts } = run.opts ?? {};

            return {
              workflowName: this.definition.name,
              input: await this.encryptInputIfEnabled(run.input),
              options: {
                ...baseOpts,
                ...restOpts,
                childIndex: (baseOpts.childIndex ?? 0) + i + batchIndex,
                desiredWorkerId: sticky ? parentRunContext?.desiredWorkerId : undefined,
                childKey: run.opts?.childKey,
              },
            };
          })
        )
      );
      resp = resp.concat(batchResp);
    }

    resp.forEach((ref) => {
      if (_standaloneTaskName) {
        ref._standaloneTaskName = _standaloneTaskName;
      }
      ref.defaultSignal = inheritedSignal;
    });

    return resp;
  }

  /**
   * @alias run
   * Triggers a workflow run and waits for the result.
   * @template I - The input type for the workflow
   * @template O - The return type of the workflow
   * @param input - The input data for the workflow
   * @param options - Configuration options for the workflow run
   * @returns A promise that resolves with the workflow result
   */
  async runAndWait(input: I, options?: RunOpts, _standaloneTaskName?: string): Promise<O>;
  async runAndWait(input: I[], options?: RunOpts, _standaloneTaskName?: string): Promise<O[]>;
  async runAndWait(
    input: I | I[],
    options?: RunOpts,
    _standaloneTaskName?: string
  ): Promise<O | O[]> {
    if (!this.client) {
      throw UNBOUND_ERR;
    }

    // note: typescript is not smart enough to infer that input is an array
    return Array.isArray(input)
      ? this.run(input, options, _standaloneTaskName)
      : this.run(input, options, _standaloneTaskName);
  }
  /**
   * Executes the workflow with the given input and awaits the results.
   * @param input The input data for the workflow.
   * @param options Optional configuration for this workflow run.
   * @returns A promise that resolves with the workflow result.
   * @throws Error if the workflow is not bound to a Hatchet client.
   */
  async run(input: I, options?: RunOpts, _standaloneTaskName?: string): Promise<O>;
  async run(input: I[], options?: RunOpts, _standaloneTaskName?: string): Promise<O[]>;
  async run(input: I | I[], options?: RunOpts, _standaloneTaskName?: string): Promise<O | O[]> {
    if (!this.client) {
      throw UNBOUND_ERR;
    }

    const durableCtx = parentRunContextManager.getContext()?.durableContext;
    if (durableCtx) {
      if (Array.isArray(input)) {
        return durableCtx.spawnChildren(
          input.map((inp) => ({ workflow: this, input: inp, options }))
        );
      }
      return durableCtx.spawnChild(this, input, options);
    }

    if (Array.isArray(input)) {
      const refs = await this.runNoWait(input, options, _standaloneTaskName);
      if (options?.returnExceptions) {
        const settled = await Promise.allSettled(refs.map((ref) => ref.result()));
        return settled.map((s) => {
          if (s.status === 'fulfilled') {
            return s.value;
          }
          const { reason } = s;
          if (reason instanceof Error) {
            return reason;
          }
          return new Error(Array.isArray(reason) ? reason.join('; ') : String(reason));
        }) as O[];
      }
      return Promise.all(refs.map((ref) => ref.result()));
    }

    const res = await this.runNoWait(input, options, _standaloneTaskName);
    return res.result();
  }

  /**
   * Executes many workflow runs and waits for all results.
   * @param runs A list of run requests containing input and per-run options.
   * @returns Results in the same order as input runs.
   */
  async runMany(runs: RunManyOpt<I>[], _standaloneTaskName?: string): Promise<O[]> {
    if (!this.client) {
      throw UNBOUND_ERR;
    }

    const durableCtx = parentRunContextManager.getContext()?.durableContext;
    if (durableCtx) {
      return durableCtx.spawnChildren(
        runs.map((run) => ({
          workflow: this,
          input: run.input,
          options: run.opts,
        }))
      );
    }

    const refs = await this.runManyNoWait(runs, _standaloneTaskName);
    const returnExceptions = runs.some((run) => run.opts?.returnExceptions);

    if (returnExceptions) {
      const settled = await Promise.allSettled(refs.map((ref) => ref.result()));
      return settled.map((s) => {
        if (s.status === 'fulfilled') {
          return s.value;
        }
        const { reason } = s;
        if (reason instanceof Error) {
          return reason;
        }
        return new Error(Array.isArray(reason) ? reason.join('; ') : String(reason));
      }) as O[];
    }

    return Promise.all(refs.map((ref) => ref.result()));
  }

  /**
   * Schedules a workflow to run at a specific date and time in the future.
   * @param enqueueAt The date when the workflow should be triggered.
   * @param input The input data for the workflow.
   * @param options Optional configuration for this workflow run.
   * @returns A promise that resolves with the scheduled workflow details.
   * @throws Error if the workflow is not bound to a Hatchet client.
   */
  async schedule(enqueueAt: Date, input: I, options?: RunOpts): Promise<ScheduledWorkflows> {
    if (!this.client) {
      throw UNBOUND_ERR;
    }

    // If called from within a cancelled parent task, do not enqueue scheduled work.
    throwIfAborted(parentRunContextManager.getContext()?.signal, {
      isTrigger: true,
      warn: (message) => this.client!.admin.logger.warn(message),
    });

    const scheduled = this.client.scheduled.create(this.definition.name, {
      triggerAt: enqueueAt,
      input: (await this.encryptInputIfEnabled(input)) as JsonObject,
      ...(options ?? {}),
    });

    return scheduled;
  }

  /**
   * Schedules a workflow to run after a specified delay.
   * @param duration The delay in seconds before the workflow should run.
   * @param input The input data for the workflow.
   * @param options Optional configuration for this workflow run.
   * @returns A promise that resolves with the scheduled workflow details.
   * @throws Error if the workflow is not bound to a Hatchet client.
   */
  async delay(duration: number, input: I, options?: RunOpts): Promise<ScheduledWorkflows> {
    const now = Date.now();
    const triggerAt = new Date(now + duration * 1000);
    return this.schedule(triggerAt, input, options);
  }

  /**
   * Creates a cron schedule for the workflow.
   * @param name The name of the cron schedule.
   * @param expression The cron expression defining the schedule.
   * @param input The input data for the workflow.
   * @param options Optional configuration for this workflow run.
   * @returns A promise that resolves with the cron workflow details.
   * @throws Error if the workflow is not bound to a Hatchet client.
   */
  async cron(
    name: string,
    expression: string,
    input: I,
    options?: RunOpts
  ): Promise<CronWorkflows> {
    if (!this.client) {
      throw UNBOUND_ERR;
    }

    // If called from within a cancelled parent task, do not enqueue cron work.
    throwIfAborted(parentRunContextManager.getContext()?.signal, {
      isTrigger: true,
      warn: (message) => this.client!.admin.logger.warn(message),
    });

    const cronDef = this.client.crons.create(this.definition.name, {
      expression,
      input: (await this.encryptInputIfEnabled(input)) as JsonObject,
      ...(options ?? {}),
      additionalMetadata: options?.additionalMetadata,
      name,
    });

    return cronDef;
  }

  /**
   * Get metrics for the workflow.
   * @param opts Optional configuration for the metrics request.
   * @returns A promise that resolves with the workflow metrics.
   * @throws Error if the workflow is not bound to a Hatchet client.
   */
  async metrics(opts?: Omit<Parameters<MetricsClient['getTaskStatusMetrics']>[0], 'workflows'>) {
    if (!this.client) {
      throw UNBOUND_ERR;
    }

    const workflow = await this.client.workflows.get(this.definition.name);
    return this.client.metrics.getTaskStatusMetrics({
      since: opts?.since || new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString(),
      until: opts?.until || new Date().toISOString(),
      workflow_ids: [workflow.metadata.id],
    });
  }

  /**
   * Get queue metrics for the workflow.
   * @param opts Optional configuration for the metrics request.
   * @returns A promise that resolves with the workflow metrics.
   * @throws Error if the workflow is not bound to a Hatchet client.
   */
  async taskStatusMetrics(
    opts?: Omit<Parameters<MetricsClient['getTaskStatusMetrics']>[0], 'workflows'>
  ) {
    if (!this.client) {
      throw UNBOUND_ERR;
    }

    const workflow = await this.client.workflows.get(this.definition.name);

    return this.client.metrics.getTaskStatusMetrics({
      since: opts?.since || new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString(),
      until: opts?.until || new Date().toISOString(),
      workflow_ids: [workflow.metadata.id],
    });
  }

  /**
   * Get the current state of the workflow.
   * @returns A promise that resolves with the workflow state.
   * @throws Error if the workflow is not bound to a Hatchet client.
   */
  get() {
    if (!this.client) {
      throw UNBOUND_ERR;
    }

    return this.client.workflows.get(this);
  }

  /**
   * Pause the workflow. While paused, new runs of the workflow are queued but not started.
   * @param opts - The options for the pause operation.
   * @returns A promise that resolves to the updated workflow.
   * @throws Error if the workflow is not bound to a Hatchet client.
   */
  pause(opts: PauseWorkflowOpts) {
    if (!this.client) {
      throw UNBOUND_ERR;
    }

    return this.client.workflows.pause(this, opts);
  }

  /**
   * Unpause the workflow.
   * @returns A promise that resolves to the updated workflow.
   * @throws Error if the workflow is not bound to a Hatchet client.
   */
  unpause() {
    if (!this.client) {
      throw UNBOUND_ERR;
    }

    return this.client.workflows.unpause(this);
  }

  /**
   * @deprecated use definition.name instead
   * @hidden
   */
  get id() {
    return this.definition.name;
  }

  /**
   * Get the friendly name of the workflow.
   * @returns The name of the workflow.
   */
  get name() {
    return this.definition.name;
  }
  /**
   * Create an MCP tool from a workflow. Supports both Claude and OpenAI agent sdks.
   * @param sdk The agent SDK the tool will be used with.
   * @param args Optional arguments passed to create the MCP tool object.
   * @returns The MCP tool object.
   **/
  mcpTool(
    sdk: 'claude',
    ...args: Tail<Parameters<AgentSdkFuncMap['claude']>>
  ): SdkMcpToolDefinition;
  mcpTool(sdk: 'openai', ...args: Tail<Parameters<AgentSdkFuncMap['openai']>>): FunctionTool;
  mcpTool<K extends AgentSdk>(sdk: K, ...args: any): SdkMcpToolDefinition | FunctionTool {
    if (sdk === 'openai') {
      // eslint-disable-next-line @typescript-eslint/no-require-imports
      const { OpenAIToolFunc } = require('./agent/openai');
      return OpenAIToolFunc(this, ...args);
    }
    // eslint-disable-next-line @typescript-eslint/no-require-imports
    const { ClaudeToolFunc } = require('./agent/claude');
    return ClaudeToolFunc(this, ...args);
  }
}

/**
 * A Hatchet workflow, which lets you define tasks and perform actions on the workflow.
 *
 * Workflows in Hatchet represent coordinated units of work that can be triggered,
 * scheduled, or run on a cron schedule. Each workflow can contain multiple tasks
 * that can be arranged in dependencies (DAGs), with customized retry behavior,
 * timeouts, concurrency controls, and more.
 *
 * Example:
 * ```typescript
 * import { hatchet } from './hatchet-client';
 *
 * type MyInput = { name: string };
 *
 * const workflow = hatchet.workflow<MyInput>({
 *   name: 'my-workflow',
 * });
 *
 * workflow.task({
 *   name: 'greet',
 *   fn: async (input) => {
 *     return { message: `Hello, ${input.name}!` };
 *   },
 * });
 *
 * // Run the workflow
 * await workflow.run({ name: 'World' });
 * ```
 *
 * Workflows support various execution patterns, including:
 * - One-time execution with `run()` and `runNoWait()`
 * - Scheduled execution with `schedule()`
 * - Cron-based recurring execution with `cron()`
 * - Bulk execution by passing an array input to `run()` and `runNoWait()`
 * - Per-run bulk execution options with `runMany()` and `runManyNoWait()`
 *
 * Tasks within workflows can be defined with `workflow.task()` or
 * `workflow.durableTask()` and arranged into complex dependency patterns.
 */
export class WorkflowDeclaration<
  I extends InputType = UnknownInputType,
  O extends OutputType = void,
  MiddlewareBefore extends Record<string, any> = {},
> extends BaseWorkflowDeclaration<I, O> {
  /**
   * Adds a task to the workflow.
   * The return type will be either the property on O that corresponds to the task name,
   * or if there is no matching property, the inferred return type of the function.
   * @template Name The literal string name of the task.
   * @template Fn The type of the task function.
   * @param options The task configuration options.
   * @returns The task options that were added.
   */
  task<
    Name extends string,
    Fn extends (Name extends keyof O
      ? (
          input: I & MiddlewareBefore,
          ctx: Context<I & MiddlewareBefore>
        ) => O[Name] extends OutputType ? O[Name] | Promise<O[Name]> : void
      : (input: I & MiddlewareBefore, ctx: Context<I & MiddlewareBefore>) => void),
    FnReturn = ReturnType<Fn> extends Promise<infer P> ? P : ReturnType<Fn>,
    TO extends OutputType = Name extends keyof O
      ? O[Name] extends OutputType
        ? O[Name]
        : never
      : FnReturn extends OutputType
        ? FnReturn
        : never,
  >(
    options:
      | (Omit<CreateWorkflowTaskOpts<I, TO>, 'fn'> & {
          name: Name;
          fn?: Fn;
        })
      | TaskWorkflowDeclaration<I, TO>
  ): CreateWorkflowTaskOpts<I, TO> {
    let typedOptions: CreateWorkflowTaskOpts<I, TO>;

    if (options instanceof TaskWorkflowDeclaration) {
      typedOptions = options.taskDef;
    } else {
      typedOptions = options as CreateWorkflowTaskOpts<I, TO>;
    }

    this.definition._tasks.push(typedOptions);
    return typedOptions;
  }

  /**
   * Adds a batch task to the workflow. Batch tasks buffer concurrent runs until Hatchet
   * flushes the batch (size reached or flush interval), then invoke the handler once with
   * all buffered inputs keyed by each run's task-run external id. The handler must return
   * a Record mapping each id to its output, or set `batch.broadcastOutput` to return the
   * same result to all callers. retries is always forced to 0 for batch tasks.
   *
   * Preview: batch tasks are in beta and may change in future releases.
   * @template Fn The type of the batch task function.
   * @param options The batch task configuration options.
   * @returns The task options that were added.
   */
  batchTask<
    Fn extends BatchTaskFn<TI, TO>,
    TI extends InputType = Parameters<Fn>[0] extends Record<string, infer II>
      ? II extends InputType
        ? II
        : UnknownInputType
      : UnknownInputType,
    TO extends OutputType = ReturnType<Fn> extends Promise<infer P>
      ? P extends OutputType
        ? P
        : void
      : ReturnType<Fn> extends OutputType
        ? ReturnType<Fn>
        : void,
  >(
    options: {
      fn: Fn;
      batch: BatchTaskConfig;
    } & Omit<CreateBatchTaskWorkflowOpts<TI, TO>, 'fn' | 'batch' | 'name'> & { name: string }
  ): CreateWorkflowTaskOpts<TI, TO> {
    const { fn, batch, ...rest } = options;
    const wrappedFn = wrapBatchFn(fn, !!batch.broadcastOutput);
    const typedOptions = { ...rest, fn: wrappedFn, batch } as unknown as CreateWorkflowTaskOpts<
      TI,
      TO
    >;

    this.definition._tasks.push(typedOptions);
    return typedOptions;
  }

  /**
   * Adds an onFailure task to the workflow.
   * This will only run if any task in the workflow fails.
   * @template Name The literal string name of the task.
   * @template L The inferred return type of the task function.
   * @param options The task configuration options.
   * @returns The task options that were added.
   */
  onFailure<Name extends string, L extends OutputType>(
    options:
      | (Omit<CreateOnFailureTaskOpts<I, TaskOutputType<O, Name, L>>, 'fn'> & {
          fn: (
            input: I,
            ctx: Context<I>
          ) => TaskOutputType<O, Name, L> | Promise<TaskOutputType<O, Name, L>>;
        })
      | TaskWorkflowDeclaration<any, any>
  ): CreateWorkflowTaskOpts<I, TaskOutputType<O, Name, L>> {
    let typedOptions: CreateWorkflowTaskOpts<I, TaskOutputType<O, Name, L>>;

    if (options instanceof TaskWorkflowDeclaration) {
      typedOptions = options.taskDef;
    } else {
      typedOptions = options as CreateWorkflowTaskOpts<I, TaskOutputType<O, Name, L>>;
    }

    if (this.definition.onFailure) {
      this.client?.logger.warn(`onFailure task will override existing onFailure task`);
    }

    this.definition.onFailure = typedOptions;
    return typedOptions;
  }

  /**
   * Adds an onSuccess task to the workflow.
   * This will only run if all tasks in the workflow complete successfully.
   * @template Name The literal string name of the task.
   * @template L The inferred return type of the task function.
   * @param options The task configuration options.
   * @returns The task options that were added.
   */
  onSuccess<Name extends string, L extends OutputType>(
    options:
      | (Omit<CreateOnSuccessTaskOpts<I, TaskOutputType<O, Name, L>>, 'fn'> & {
          fn: (
            input: I,
            ctx: Context<I>
          ) => TaskOutputType<O, Name, L> | Promise<TaskOutputType<O, Name, L>>;
        })
      // FIXME this should be CreateOnSuccessTaskOpts to remove the name, but this is technically a breaking change
      | TaskWorkflowDeclaration<any, any>
  ): CreateWorkflowTaskOpts<I, TaskOutputType<O, Name, L>> {
    let typedOptions: CreateWorkflowTaskOpts<I, TaskOutputType<O, Name, L>>;

    if (options instanceof TaskWorkflowDeclaration) {
      typedOptions = options.taskDef;
    } else {
      typedOptions = options as CreateWorkflowTaskOpts<I, TaskOutputType<O, Name, L>>;
    }

    if (this.definition.onSuccess) {
      this.client?.logger.warn(`onSuccess task will override existing onSuccess task`);
    }

    this.definition.onSuccess = typedOptions;
    return typedOptions;
  }

  /**
   * Adds a durable task to the workflow.
   * The return type will be either the property on O that corresponds to the task name,
   * or if there is no matching property, the inferred return type of the function.
   * @template Name The literal string name of the task.
   * @template Fn The type of the task function.
   * @param options The task configuration options.
   * @returns The task options that were added.
   */
  durableTask<
    Name extends string,
    Fn extends (Name extends keyof O
      ? (
          input: I & MiddlewareBefore,
          ctx: DurableContext<I & MiddlewareBefore>
        ) => O[Name] extends OutputType ? O[Name] | Promise<O[Name]> : void
      : (input: I & MiddlewareBefore, ctx: DurableContext<I & MiddlewareBefore>) => void),
    FnReturn = ReturnType<Fn> extends Promise<infer P> ? P : ReturnType<Fn>,
    TO extends OutputType = Name extends keyof O
      ? O[Name] extends OutputType
        ? O[Name]
        : never
      : FnReturn extends OutputType
        ? FnReturn
        : never,
  >(
    options: Omit<CreateWorkflowTaskOpts<I, TO>, 'fn' | 'slotCost' | 'batch'> & {
      name: Name;
      fn: Fn;
    }
  ): CreateWorkflowDurableTaskOpts<I, TO> {
    const typedOptions = options as unknown as CreateWorkflowDurableTaskOpts<I, TO>;
    this.definition._durableTasks.push(typedOptions);
    return typedOptions;
  }
}

/**
 * A standalone task declaration that can be run like a workflow.
 *
 * `TaskWorkflowDeclaration` is returned by `hatchet.task(...)` and wraps a single
 * task definition while exposing the same execution helpers as workflows, such as
 * `run()`, `runNoWait()`, `schedule()`, and `cron()` (inherited from
 * `BaseWorkflowDeclaration`).
 *
 * Example:
 * ```typescript
 * const greet = hatchet.task<{ name: string }, { message: string }>({
 *   name: 'greet',
 *   fn: async (input) => ({ message: `Hello, ${input.name}!` }),
 * });
 *
 * await greet.run({ name: 'World' });
 * const ref = await greet.runNoWait({ name: 'World' });
 * ```
 *
 * @template I The input type for the standalone task.
 * @template O The output type returned by the standalone task.
 * @template GlobalInput - Global input type from the client, merged into all run/schedule/cron input signatures.
 * @template MiddlewareBefore - Extra fields added to the task fn input by pre-middleware hooks.
 * @template MiddlewareAfter - Extra fields merged into the task output by post-middleware hooks.
 */
export class TaskWorkflowDeclaration<
  I extends InputType = UnknownInputType,
  O extends OutputType = void,
  GlobalInput extends Record<string, any> = {},
  GlobalOutput extends Record<string, any> = {},
  _MiddlewareBefore extends Record<string, any> = {},
  MiddlewareAfter extends Record<string, any> = {},
> extends BaseWorkflowDeclaration<I, O> {
  _standalone_task_name: string;

  constructor(options: CreateTaskWorkflowOpts<any, any>, client?: IHatchetClient) {
    // strip out the concurrency options, because those do not need to be provided to the workflow options.
    // if they are, it will cause the concurrency strategy to have a parentId (from the workflow that doesn't really exist)
    // causing a fallback to the slow concurrency evaluation
    // eslint-disable-next-line @typescript-eslint/no-unused-vars
    const { concurrency, ...workflowOpts } = options;
    super({ ...workflowOpts }, client);

    this._standalone_task_name = options.name;

    this.definition._tasks.push({
      ...options,
    });
  }

  /**
   * Triggers a task run and waits for the result.
   * @param input - The input data for the task, including global input fields.
   * @param options - Optional configuration for this task run.
   * @returns A promise that resolves with the task output merged with post-middleware fields.
   */
  async runAndWait(
    input: I & GlobalInput,
    options?: RunOpts
  ): Promise<O & Resolved<GlobalOutput, MiddlewareAfter>>;
  /** @hidden */
  async runAndWait(
    input: (I & GlobalInput)[],
    options?: RunOpts
  ): Promise<(O & Resolved<GlobalOutput, MiddlewareAfter>)[]>;
  async runAndWait(
    input: (I & GlobalInput) | (I & GlobalInput)[],
    options?: RunOpts
  ): Promise<
    (O & Resolved<GlobalOutput, MiddlewareAfter>) | (O & Resolved<GlobalOutput, MiddlewareAfter>)[]
  > {
    return Array.isArray(input)
      ? (super.runAndWait(input, options, this._standalone_task_name) as Promise<
          (O & Resolved<GlobalOutput, MiddlewareAfter>)[]
        >)
      : (super.runAndWait(input, options, this._standalone_task_name) as Promise<
          O & Resolved<GlobalOutput, MiddlewareAfter>
        >);
  }

  /**
   * Triggers a task run and waits for the result.
   * @param input - The input data for the task, including global input fields.
   * @param options - Optional configuration for this task run.
   * @returns A promise that resolves with the task output merged with post-middleware fields.
   */
  async run(
    input: I & GlobalInput,
    options?: RunOpts
  ): Promise<O & Resolved<GlobalOutput, MiddlewareAfter>>;
  /** @hidden */
  async run(
    input: (I & GlobalInput)[],
    options?: RunOpts
  ): Promise<(O & Resolved<GlobalOutput, MiddlewareAfter>)[]>;
  async run(
    input: (I & GlobalInput) | (I & GlobalInput)[],
    options?: RunOpts
  ): Promise<
    (O & Resolved<GlobalOutput, MiddlewareAfter>) | (O & Resolved<GlobalOutput, MiddlewareAfter>)[]
  > {
    return Array.isArray(input)
      ? (super.run(input, options, this._standalone_task_name) as Promise<
          (O & Resolved<GlobalOutput, MiddlewareAfter>)[]
        >)
      : (super.run(input, options, this._standalone_task_name) as Promise<
          O & Resolved<GlobalOutput, MiddlewareAfter>
        >);
  }

  /**
   * Triggers a task run without waiting for completion.
   * @param input - The input data for the task, including global input fields.
   * @param options - Optional configuration for this task run.
   * @returns A WorkflowRunRef containing the run ID and methods to get results.
   */
  async runNoWait(
    input: I & GlobalInput,
    options?: RunOpts
  ): Promise<WorkflowRunRef<O & Resolved<GlobalOutput, MiddlewareAfter>>>;
  async runNoWait(
    input: (I & GlobalInput)[],
    options?: RunOpts
  ): Promise<WorkflowRunRef<O & Resolved<GlobalOutput, MiddlewareAfter>>[]>;
  async runNoWait(
    input: (I & GlobalInput) | (I & GlobalInput)[],
    options?: RunOpts
  ): Promise<
    | WorkflowRunRef<O & Resolved<GlobalOutput, MiddlewareAfter>>
    | WorkflowRunRef<O & Resolved<GlobalOutput, MiddlewareAfter>>[]
  > {
    return Array.isArray(input)
      ? (super.runNoWait(input, options, this._standalone_task_name) as Promise<
          WorkflowRunRef<O & Resolved<GlobalOutput, MiddlewareAfter>>[]
        >)
      : (super.runNoWait(input, options, this._standalone_task_name) as Promise<
          WorkflowRunRef<O & Resolved<GlobalOutput, MiddlewareAfter>>
        >);
  }

  /**
   * Triggers many task runs and waits for all results.
   * @param runs - The list of inputs and optional per-run options.
   * @returns A promise that resolves with ordered task outputs.
   */
  async runMany(
    runs: RunManyOpt<I & GlobalInput>[]
  ): Promise<(O & Resolved<GlobalOutput, MiddlewareAfter>)[]> {
    return super.runMany(runs, this._standalone_task_name) as Promise<
      (O & Resolved<GlobalOutput, MiddlewareAfter>)[]
    >;
  }

  /**
   * Triggers many task runs without waiting for completion.
   * @param runs - The list of inputs and optional per-run options.
   * @returns WorkflowRunRef values for each scheduled run.
   */
  async runManyNoWait(
    runs: RunManyOpt<I & GlobalInput>[]
  ): Promise<WorkflowRunRef<O & Resolved<GlobalOutput, MiddlewareAfter>>[]> {
    return super.runManyNoWait(runs, this._standalone_task_name) as Promise<
      WorkflowRunRef<O & Resolved<GlobalOutput, MiddlewareAfter>>[]
    >;
  }

  /**
   * Schedules the task to run at a specific date and time.
   * @param enqueueAt - The date when the task should be triggered.
   * @param input - The input data for the task, including global input fields.
   * @param options - Optional configuration for this task run.
   * @returns A promise that resolves with the scheduled workflow details.
   */
  async schedule(
    enqueueAt: Date,
    input: I & GlobalInput,
    options?: RunOpts
  ): Promise<ScheduledWorkflows> {
    return super.schedule(enqueueAt, input, options);
  }

  /**
   * Schedules the task to run after a specified delay.
   * @param duration - The delay in seconds before the task should run.
   * @param input - The input data for the task, including global input fields.
   * @param options - Optional configuration for this task run.
   * @returns A promise that resolves with the scheduled workflow details.
   */
  async delay(
    duration: number,
    input: I & GlobalInput,
    options?: RunOpts
  ): Promise<ScheduledWorkflows> {
    return super.delay(duration, input, options);
  }

  /**
   * Creates a cron schedule for the task.
   * @param name - The name of the cron schedule.
   * @param expression - The cron expression defining the schedule.
   * @param input - The input data for the task, including global input fields.
   * @param options - Optional configuration for this task run.
   * @returns A promise that resolves with the cron workflow details.
   */
  async cron(
    name: string,
    expression: string,
    input: I & GlobalInput,
    options?: RunOpts
  ): Promise<CronWorkflows> {
    return super.cron(name, expression, input, options);
  }

  // Returns the underlying task definition for this declaration.
  get taskDef() {
    return this.definition._tasks[0];
  }
}

/**
 * Creates a new task workflow declaration with types inferred from the function parameter.
 * @template Fn The type of the task function
 * @param options The task configuration options.
 * @param client Optional Hatchet client instance.
 * @returns A new TaskWorkflowDeclaration with inferred types.
 */
export function CreateTaskWorkflow<
  Fn extends (input: I, ctx?: any) => O | Promise<O>,
  I extends InputType = Parameters<Fn>[0],
  O extends OutputType = ReturnType<Fn> extends Promise<infer P>
    ? P extends OutputType
      ? P
      : void
    : ReturnType<Fn> extends OutputType
      ? ReturnType<Fn>
      : void,
>(
  options: {
    fn: Fn;
  } & Omit<CreateTaskWorkflowOpts<I, O>, 'fn'>,
  client?: IHatchetClient
): TaskWorkflowDeclaration<I, O> {
  return new TaskWorkflowDeclaration<I, O>(options as any, client);
}

/**
 * Wraps a user-provided batch task handler so it always resolves to a Record keyed by
 * batch member id, regardless of whether the handler itself uses broadcastOutput. When
 * broadcastOutput is set, the handler's single return value is copied to every member id
 * present in the input. Otherwise, the handler's returned Record must have exactly the
 * same key set as the input; a mismatch throws, which fails every member of the batch
 * uniformly (matching the behavior of an uncaught error from the handler itself).
 */
function wrapBatchFn(
  fn: BatchTaskFn<any, any>,
  broadcastOutput: boolean
): (input: Record<string, any>, ctx: Context<any>) => Promise<Record<string, any>> {
  return async (input: Record<string, any>, ctx: Context<any>) => {
    const result = await fn(input, ctx);

    if (broadcastOutput) {
      return Object.fromEntries(Object.keys(input).map((id) => [id, result]));
    }

    if (typeof result !== 'object' || result === null || Array.isArray(result)) {
      throw new HatchetError(
        'batch task handler must return an object keyed by batch member id when broadcastOutput is false'
      );
    }

    const inputKeys = Object.keys(input);
    const resultKeys = Object.keys(result as Record<string, any>);
    const missing = inputKeys.filter((k) => !resultKeys.includes(k));
    const extra = resultKeys.filter((k) => !inputKeys.includes(k));

    if (missing.length > 0 || extra.length > 0) {
      throw new HatchetError(
        `batch task handler result keys do not match batch member ids (missing=${missing.join(', ')}, extra=${extra.join(', ')})`
      );
    }

    return result as Record<string, any>;
  };
}

/**
 * Creates a new batch task workflow declaration, with the handler's single return value
 * broadcast to every member of the batch.
 * @template Fn The type of the batch task function
 * @param options The batch task configuration options.
 * @param client Optional Hatchet client instance.
 * @returns A new TaskWorkflowDeclaration with inferred types.
 *
 * Preview: batch tasks are in beta and may change in future releases.
 */
export function CreateBatchTaskWorkflow<
  Fn extends (input: Record<string, I>, ctx: Context<Record<string, I>>) => O | Promise<O>,
  I extends InputType = Parameters<Fn>[0] extends Record<string, infer II>
    ? II extends InputType
      ? II
      : UnknownInputType
    : UnknownInputType,
  O extends OutputType = ReturnType<Fn> extends Promise<infer P>
    ? P extends OutputType
      ? P
      : void
    : ReturnType<Fn> extends OutputType
      ? ReturnType<Fn>
      : void,
>(
  options: {
    fn: Fn;
    batch: BatchTaskConfig & { broadcastOutput: true };
  } & Omit<CreateBatchTaskWorkflowOpts<I, O>, 'fn' | 'batch'>,
  client?: IHatchetClient
): TaskWorkflowDeclaration<I, O>;
/**
 * Creates a new batch task workflow declaration. The handler receives a Record keyed by
 * batch member id and must return a Record with the exact same key set.
 * @template Fn The type of the batch task function
 * @param options The batch task configuration options.
 * @param client Optional Hatchet client instance.
 * @returns A new TaskWorkflowDeclaration with inferred types.
 *
 * Preview: batch tasks are in beta and may change in future releases.
 */
export function CreateBatchTaskWorkflow<
  Fn extends (
    input: Record<string, I>,
    ctx: Context<Record<string, I>>
  ) => Record<string, O> | Promise<Record<string, O>>,
  I extends InputType = Parameters<Fn>[0] extends Record<string, infer II>
    ? II extends InputType
      ? II
      : UnknownInputType
    : UnknownInputType,
  O extends OutputType = ReturnType<Fn> extends Promise<infer P>
    ? P extends Record<string, infer OO>
      ? OO extends OutputType
        ? OO
        : void
      : void
    : ReturnType<Fn> extends Record<string, infer OO>
      ? OO extends OutputType
        ? OO
        : void
      : void,
>(
  options: {
    fn: Fn;
    batch: BatchTaskConfig & { broadcastOutput?: false };
  } & Omit<CreateBatchTaskWorkflowOpts<I, O>, 'fn' | 'batch'>,
  client?: IHatchetClient
): TaskWorkflowDeclaration<I, O>;
export function CreateBatchTaskWorkflow(
  options: { fn: BatchTaskFn<any, any>; batch: BatchTaskConfig } & Omit<
    CreateBatchTaskWorkflowOpts<any, any>,
    'fn' | 'batch'
  >,
  client?: IHatchetClient
): TaskWorkflowDeclaration<any, any> {
  const { fn, batch, ...rest } = options;
  const wrappedFn = wrapBatchFn(fn, !!batch.broadcastOutput);

  return new TaskWorkflowDeclaration<any, any>(
    { ...rest, fn: wrappedFn, batch, retries: 0 } as any,
    client
  );
}

/**
 * Creates a new workflow instance.
 * @template I The input type for the workflow.
 * @template O The return type of the workflow.
 * @param options The options for creating the workflow. Optionally include a Zod schema
 *                via the `input` field to generate a JSON Schema for the backend.
 * @param client Optional Hatchet client instance.
 * @returns A new Workflow instance.
 */
export function CreateWorkflow<I extends InputType = UnknownInputType, O extends OutputType = void>(
  options: CreateWorkflowOpts,
  client?: IHatchetClient
): WorkflowDeclaration<I, O> {
  return new WorkflowDeclaration<I, O>(options, client);
}

/**
 * Creates a new durable task workflow declaration with types inferred from the function parameter.
 * @template Fn The type of the durable task function
 * @param options The durable task configuration options.
 * @param client Optional Hatchet client instance.
 * @returns A new TaskWorkflowDeclaration with inferred types.
 */
export function CreateDurableTaskWorkflow<
  // Extract input and return types from the function, but ensure they extend JsonObject
  Fn extends (input: I, ctx: DurableContext<I>) => O | Promise<O>,
  I extends JsonObject = Parameters<Fn>[0],
  O extends JsonObject = ReturnType<Fn> extends Promise<infer P>
    ? P extends JsonObject
      ? P
      : never
    : ReturnType<Fn> extends JsonObject
      ? ReturnType<Fn>
      : never,
>(
  options: {
    fn: Fn;
  } & Omit<CreateWorkflowDurableTaskOpts<I, O>, 'fn'>,
  client?: IHatchetClient
): TaskWorkflowDeclaration<I, O> {
  // Note: We're using TaskWorkflowDeclaration here since task and durableTask
  // share the same declaration structure but with different task types
  const taskWorkflow = new TaskWorkflowDeclaration<I, O>(options as any, client);

  // Move the task from tasks to durableTasks
  if (taskWorkflow.definition._tasks.length > 0) {
    const [task] = taskWorkflow.definition._tasks;
    taskWorkflow.definition._tasks = [];
    taskWorkflow.definition._durableTasks.push(task);
  }

  return taskWorkflow;
}
