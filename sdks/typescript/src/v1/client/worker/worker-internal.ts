import HatchetError, { getErrorMessage } from '@util/errors/hatchet-error';
import { serializePayload } from '@hatchet/util/serialize-payload';
import {
  TaskRunTerminatedError,
  isTaskRunTerminatedError,
} from '@util/errors/task-run-terminated-error';
import { ActionListener } from '@clients/dispatcher/action-listener';
import {
  Action,
  ActionKey,
  createActionId,
  workflowNameFromAction,
} from '@clients/dispatcher/action';
import {
  StepActionEvent,
  StepActionEventType,
  ActionType,
  GroupKeyActionEvent,
  GroupKeyActionEventType,
  BatchActionEvent,
  actionTypeFromJSON,
} from '@hatchet/protoc/dispatcher';
import HatchetPromise, { CancellationReason } from '@util/hatchet-promise/hatchet-promise';
import { actionMap, Logger, taskRunLog } from '@hatchet/util/logger';
import { BaseWorkflowDeclaration, WorkflowDefinition, HatchetClient } from '@hatchet/v1';
import { NonRetryableError, RetryAfterError } from '@hatchet/v1/task';
import { decryptPayloadIfEncrypted, isEncryptedPayload } from '@hatchet/v1/encrypted-payload';

import { WorkerLabels } from '@hatchet/clients/dispatcher/dispatcher-client';
import { applyNamespace } from '@hatchet/util/apply-namespace';
import { parseJSON } from '@hatchet/util/parse';
import sleep from '@hatchet/util/sleep';
import { throwIfAborted } from '@hatchet/util/abort-error';
import { Context, DurableContext } from './context';
import { parentRunContextManager } from '../../parent-run-context-vars';
import { installAsyncLocalParentRunContext } from '../../parent-run-context-storage';
import { normalizeWorkflowDefinition, onFailureTaskName, workflowToProto } from './workflow-proto';
import { HealthServer, workerStatus, type WorkerStatus } from './health-server';
import { SlotConfig } from '../../slot-types';
import { DurableEvictionManager } from './eviction/eviction-manager';
import { EvictionPolicy, DEFAULT_DURABLE_TASK_EVICTION_POLICY } from './eviction/eviction-policy';
import { DurableRunRecord } from './eviction/eviction-cache';
import { MinEngineVersion, supportsEviction, supportsRetryAfter } from './engine-version';

export {
  assertValidConcurrencyArr,
  mapBatchConfigPb,
  mapConcurrencyPb,
  mapRateLimitPb,
  mapSlotRequestsPb,
  resolveExecutionTimeout,
  resolveScheduleTimeout,
  taskConcurrencyArr,
} from './workflow-proto';

// Tasks read the parent run context across awaits; the worker is the only place that
// enters it, so it installs the AsyncLocalStorage store before any task can run.
installAsyncLocalParentRunContext();

// eslint-disable-next-line @typescript-eslint/no-unsafe-function-type
export type ActionRegistry = Record<Action['actionId'], Function>;

export interface WorkerOpts {
  name: string;
  handleKill?: boolean;
  slots?: number;
  durableSlots?: number;
  labels?: WorkerLabels;
  healthPort?: number;
  enableHealthServer?: boolean;
}

export class InternalWorker {
  client: HatchetClient;
  name: string;
  workerId: string | undefined;
  killing: boolean;
  handle_kill: boolean;

  action_registry: ActionRegistry;
  durable_action_set: Set<string> = new Set();
  encrypted_action_set: Set<string> = new Set();
  eviction_policies: Map<string, EvictionPolicy | undefined> = new Map();
  evictionManager: DurableEvictionManager | undefined;
  workflow_registry: Array<WorkflowDefinition> = [];
  listener: ActionListener | undefined;
  futures: Record<ActionKey, HatchetPromise<any>> = {};
  contexts: Record<ActionKey, Context<any, any>> = {};
  slots?: number;
  durableSlots?: number;
  slotConfig: SlotConfig;
  engineVersion: string | undefined;

  logger: Logger;

  registeredWorkflowPromises: Array<Promise<any>> = [];

  labels: WorkerLabels = {};

  healthPort: number;
  enableHealthServer: boolean;

  private healthServer: HealthServer | undefined;
  private status: WorkerStatus = workerStatus.INITIALIZED;
  private shutdownPromise: Promise<void> | undefined;

  constructor(
    client: HatchetClient,
    options: {
      name: string;
      handleKill?: boolean;
      slots?: number;
      durableSlots?: number;
      slotConfig?: SlotConfig;
      labels?: WorkerLabels;
    }
  ) {
    this.client = client;
    this.name = applyNamespace(options.name, this.client.config.namespace);
    this.action_registry = {};
    this.slots = options.slots;
    this.durableSlots = options.durableSlots;
    this.slotConfig = options.slotConfig || {};

    this.labels = options.labels || {};

    this.enableHealthServer = client.config.healthcheck?.enabled ?? false;
    this.healthPort = client.config.healthcheck?.port ?? 8001;

    this.killing = false;
    this.handle_kill = options.handleKill === undefined ? true : options.handleKill;

    process.on('SIGTERM', () => this.exitGracefully(this.handle_kill));
    process.on('SIGINT', () => this.exitGracefully(this.handle_kill));

    this.logger = client.config.logger(`Worker/${this.name}`, this.client.config.log_level);

    if (this.enableHealthServer && this.healthPort) {
      this.initializeHealthServer();
    }
  }

  private initializeHealthServer(): void {
    if (!this.healthPort) {
      this.logger.warn('Health server enabled but no port specified');
      return;
    }

    this.healthServer = new HealthServer(
      this.healthPort,
      () => this.status,
      this.name,
      () => this.getAvailableSlots(),
      () => this.getRegisteredActions(),
      () => this.getFilteredLabels(),
      this.logger
    );
  }

  private getAvailableSlots(): number {
    // sum all the slots in the slot config
    const totalSlots = Object.values(this.slotConfig).reduce((acc, curr) => acc + curr, 0);
    const currentRuns = Object.keys(this.futures).length;
    return Math.max(0, totalSlots - currentRuns);
  }

  private getRegisteredActions(): string[] {
    return Object.keys(this.action_registry);
  }

  private getFilteredLabels(): Record<string, string | number> {
    const filtered: Record<string, string | number> = {};
    for (const [key, value] of Object.entries(this.labels)) {
      if (value !== undefined) {
        filtered[key] = value;
      }
    }
    return filtered;
  }

  private setStatus(status: WorkerStatus): void {
    this.status = status;
    this.logger.debug(`Worker status changed to: ${status}`);
  }

  registerDurableActions(workflow: WorkflowDefinition) {
    const newActions = workflow._durableTasks
      .filter((task) => !!task.fn)
      .reduce<ActionRegistry>((acc, task) => {
        const actionId = createActionId(
          applyNamespace(workflow.name, this.client.config.namespace),
          task.name
        );
        acc[actionId] = (ctx: Context<any, any>) =>
          task.fn!(ctx.input, ctx as DurableContext<any, any>);
        this.durable_action_set.add(actionId);
        if (workflow.encryptPayloads) {
          this.encrypted_action_set.add(actionId);
        }
        this.eviction_policies.set(
          actionId,
          task.evictionPolicy !== undefined
            ? task.evictionPolicy
            : DEFAULT_DURABLE_TASK_EVICTION_POLICY
        );
        return acc;
      }, {});

    this.action_registry = {
      ...this.action_registry,
      ...newActions,
    };
  }

  private registerActions(workflow: WorkflowDefinition) {
    const newActions = workflow._tasks
      .filter((task) => !!task.fn)
      .reduce<ActionRegistry>((acc, task) => {
        const actionId = createActionId(workflow.name, task.name);

        if (workflow.encryptPayloads) {
          this.encrypted_action_set.add(actionId);
        }

        if (task.batch) {
          acc[actionId] = async (ctx: Context<any, any>) => {
            const inputsByTaskRunExternalId: Record<string, unknown> = {};
            for (const [taskRunExternalId, input] of Object.entries(
              decodeBatchItems(ctx.action.actionPayload)
            )) {
              inputsByTaskRunExternalId[taskRunExternalId] = await this.decryptTaskInput(
                input,
                ctx,
                taskRunExternalId,
                workflow.name
              );
            }
            return task.fn!(inputsByTaskRunExternalId, ctx);
          };
        } else {
          acc[actionId] = (ctx: Context<any, any>) => task.fn!(ctx.input, ctx);
        }

        return acc;
      }, {});

    const onFailureFn = workflow.onFailure
      ? typeof workflow.onFailure === 'function'
        ? workflow.onFailure
        : workflow.onFailure.fn
      : undefined;

    if (onFailureFn && workflow.encryptPayloads) {
      this.encrypted_action_set.add(onFailureTaskName(workflow));
    }

    const onFailureAction = onFailureFn
      ? {
          [onFailureTaskName(workflow)]: (ctx: Context<any, any>) => onFailureFn(ctx.input, ctx),
        }
      : {};

    this.action_registry = {
      ...this.action_registry,
      ...newActions,
      ...onFailureAction,
    };
  }

  async registerWorkflow(
    initWorkflow: BaseWorkflowDeclaration<any, any>,
    durable: boolean = false
  ) {
    const { namespace } = this.client.config;
    const workflow = normalizeWorkflowDefinition(initWorkflow, { namespace, durable });

    if (workflow.encryptPayloads && !this.client.config.payload_encryptor) {
      throw new HatchetError(
        `\`${initWorkflow.name}\` sets \`encryptPayloads: true\`, but no \`payload_encryptor\` is set on the client config.`
      );
    }

    try {
      const registeredWorkflow = this.client.admin.putWorkflow(
        workflowToProto(workflow, {
          namespace,
          durable,
          requiresAuth: this.client.config.requiresAuth,
        })
      );
      this.registeredWorkflowPromises.push(registeredWorkflow);
      await registeredWorkflow;
      this.workflow_registry.push(workflow);
    } catch (e: any) {
      throw new HatchetError(`Could not register workflow: ${e.message}`, { cause: e });
    }

    this.registerActions(workflow);
  }

  private ensureEvictionManager(): DurableEvictionManager {
    if (this.evictionManager) return this.evictionManager;

    const totalDurableSlots = this.slotConfig?.durable ?? this.durableSlots ?? 0;

    this.evictionManager = new DurableEvictionManager({
      durableSlots: totalDurableSlots,
      cancelLocal: (key: ActionKey, invocationCount: number) => {
        const err = new TaskRunTerminatedError('evicted');
        const ctx = this.contexts[key] as DurableContext<any, any> | undefined;
        // A newer invocation may already be registered under this key (the
        // server restored the run before the eviction ack arrived); it must
        // not be aborted for the old invocation's eviction.
        const ctxMatchesEvictedInvocation = ctx && (ctx.invocationCount ?? 1) === invocationCount;
        if (ctx) {
          // Abort before cleanup: waiters must settle as aborted (eviction),
          // not with cleanup's generic rejection, which would surface as a
          // task failure.
          if (ctxMatchesEvictedInvocation && ctx.abortController) {
            ctx.abortController.abort(err);
          }
          this.client.durableListener.cleanupTaskState(
            ctx.action.taskRunExternalId,
            invocationCount
          );
        }
        const future = this.futures[key];
        if (future && ctxMatchesEvictedInvocation) {
          future.promise.catch(() => undefined);
          future.cancel(CancellationReason.EVICTED_BY_WORKER);
        }
      },
      requestEvictionWithAck: async (key: ActionKey, rec: DurableRunRecord, reason: string) => {
        await this.client.durableListener.sendEvictInvocation(
          rec.taskRunExternalId,
          rec.invocationCount,
          reason
        );
      },
      logger: this.logger,
    });

    this.client.durableListener.onServerEvict = (durableTaskExternalId, invocationCount) => {
      this.evictionManager?.handleServerEviction(durableTaskExternalId, invocationCount);
    };

    this.evictionManager.start();
    return this.evictionManager;
  }

  private cleanupRun(key: ActionKey, attemptContext?: Context<any, any>): void {
    const ctx = attemptContext ?? this.contexts[key];
    if (ctx instanceof DurableContext) {
      this.client.durableListener.cleanupTaskState(
        ctx.action.taskRunExternalId,
        ctx.invocationCount
      );
    }
    // A restored invocation may have re-registered under this key while this
    // attempt was shutting down; the key-owned state now belongs to it.
    if (attemptContext && this.contexts[key] !== attemptContext) return;
    this.evictionManager?.unregisterRun(key);
    delete this.futures[key];
    delete this.contexts[key];
  }

  /**
   * @important This method is instrumented by HatchetInstrumentor._patchHandleStartStepRun.
   * Keep the signature in sync with the instrumentor wrapper.
   */
  async handleStartStepRun(action: Action): Promise<Error | undefined> {
    const { actionId, taskRunExternalId, taskName } = action;
    const actionKey = action.key;

    try {
      const isDurable = this.durable_action_set.has(actionId);
      let context: Context<any, any>;

      if (isDurable) {
        const { durableListener } = this.client;
        let mgr: DurableEvictionManager | undefined;

        if (supportsEviction(this.engineVersion)) {
          await durableListener.ensureStarted(this.workerId || '');
          mgr = this.ensureEvictionManager();
          const evictionPolicy = this.eviction_policies.get(actionId);
          mgr.registerRun(
            actionKey,
            taskRunExternalId,
            action.durableTaskInvocationCount ?? 1,
            evictionPolicy
          );
        }

        context = new DurableContext(
          action,
          this.client,
          this,
          durableListener,
          mgr,
          this.engineVersion
        );
      } else {
        context = new Context(action, this.client, this);
      }

      this.contexts[actionKey] = context;

      const step = this.action_registry[actionId];

      if (!step) {
        this.logger.error(`Registered actions: '${Object.keys(this.action_registry).join(', ')}'`);
        this.logger.error(`Could not find step '${actionId}'`);
        this.cleanupRun(actionKey, context);
        return;
      }

      const run = async () => {
        const { middleware, authHandler } = this.client.config;

        const mergeInput = (extra: Record<string, any> | void) => {
          if (extra === undefined) {
            return;
          }
          const merged = { ...(context.input as any), ...extra };
          (context as any).input = merged;
          if ((context as any).data && typeof (context as any).data === 'object') {
            (context as any).data.input = merged;
          }
        };

        const decryptedInput = await this.decryptTaskInput(
          context.input,
          context,
          taskRunExternalId,
          workflowNameFromAction(action)
        );
        if (decryptedInput !== context.input) {
          context.input = decryptedInput;
          context.data.input = decryptedInput;
        }

        if (authHandler) {
          const auth = action.authContext ? parseJSON(action.authContext) : undefined;
          mergeInput(await authHandler(auth, context as any));
        }

        if (middleware?.before) {
          const hooks = Array.isArray(middleware.before) ? middleware.before : [middleware.before];
          for (const hook of hooks) {
            mergeInput(await hook(context.input, context as any));
          }
        }

        let result: any = await parentRunContextManager.runWithContext(
          {
            parentId: action.workflowRunId,
            parentTaskRunExternalId: taskRunExternalId,
            childIndex: 0,
            desiredWorkerId: this.workerId || '',
            signal: context.abortController.signal,
            durableContext: isDurable && context instanceof DurableContext ? context : undefined,
          },
          () => {
            throwIfAborted(context.abortController.signal);
            return step(context);
          }
        );

        if (middleware?.after) {
          const hooks = Array.isArray(middleware.after) ? middleware.after : [middleware.after];
          for (const hook of hooks) {
            const extra = await hook(result, context as any, context.input);
            if (extra !== undefined) {
              result = extra;
            }
          }
        }

        return this.encryptOutputIfEnabled(result, context, taskRunExternalId);
      };

      const success = async (result: any) => {
        try {
          if (context.cancelled) {
            return;
          }

          this.logger.info(taskRunLog(taskName, taskRunExternalId, 'completed'));

          const event = this.getStepActionEvent(
            action,
            StepActionEventType.STEP_EVENT_TYPE_COMPLETED,
            false,
            result || null,
            action.retryCount
          );
          await this.client.dispatcher.sendStepActionEvent(event);
        } catch (actionEventError: any) {
          this.logger.error(
            `Could not send completed action event: ${actionEventError.message || actionEventError}`
          );

          const failureEvent = this.getStepActionEvent(
            action,
            StepActionEventType.STEP_EVENT_TYPE_FAILED,
            false,
            actionEventError.message,
            action.retryCount
          );

          try {
            await this.client.dispatcher.sendStepActionEvent(failureEvent);
          } catch (failureEventError: any) {
            this.logger.error(
              `Could not send failed action event: ${failureEventError.message || failureEventError}`
            );
          }

          this.logger.error(
            `Could not send action event: ${actionEventError.message || actionEventError}`
          );
        } finally {
          this.cleanupRun(actionKey, context);
        }
      };

      const failure = async (error: any) => {
        const shouldNotRetry = error instanceof NonRetryableError;
        const retryAfterMs = this.retryAfterMs(error, actionId);

        try {
          if (context.cancelled) {
            return;
          }

          // The run was evicted or cancelled by the worker, not failed by
          // user code; the server already accounts for it.
          if (isTaskRunTerminatedError(error)) {
            return;
          }

          this.logger.error(taskRunLog(taskName, taskRunExternalId, `failed: ${error.message}`));

          if (error.stack) {
            this.logger.error(error.stack);
          }

          const event = this.getStepActionEvent(
            action,
            StepActionEventType.STEP_EVENT_TYPE_FAILED,
            shouldNotRetry,
            {
              message: error?.message,
              stack: error?.stack,
            },
            action.retryCount
          );
          event.retryAfterMs = retryAfterMs;
          await this.client.dispatcher.sendStepActionEvent(event);
        } catch (e: any) {
          this.logger.error(`Could not send action event: ${e.message}`);
        } finally {
          this.cleanupRun(actionKey, context);
        }
      };

      const future = new HatchetPromise<Error | undefined>(
        (async () => {
          let result: any;
          try {
            result = await run();
          } catch (e: any) {
            await failure(e);
            // Return error for OTel instrumentor to capture
            return e;
          }

          // Postcheck: user code may swallow AbortError; don't report completion after cancellation.
          // If we reached this point and the signal is aborted, the task likely caught/ignored cancellation.
          if (context.abortController.signal.aborted) {
            this.logger.warn(
              `Cancellation: task run ${taskRunExternalId} returned after cancellation was signaled. ` +
                `This usually means an AbortError was caught and not propagated. ` +
                `See https://docs.hatchet.run/home/cancellation`
            );
            return;
          }
          throwIfAborted(context.abortController.signal);

          await success(result);
          return undefined;
        })()
      );
      this.futures[actionKey] = future;

      // Send the action event to the dispatcher
      const event = this.getStepActionEvent(
        action,
        StepActionEventType.STEP_EVENT_TYPE_STARTED,
        false,
        undefined,
        action.retryCount
      );
      this.client.dispatcher.sendStepActionEvent(event).catch((e) => {
        this.logger.error(`Could not send action event: ${e.message}`);
      });

      try {
        return await future.promise;
      } catch (e: any) {
        if (!isTaskRunTerminatedError(e)) {
          this.logger.error(
            `Could not wait for task run ${taskRunExternalId} to finish. ` +
              `See https://docs.hatchet.run/home/cancellation for best practices on handling cancellation: `,
            e
          );
        }
      } finally {
        this.cleanupRun(actionKey, context);
      }
    } catch (e: any) {
      this.cleanupRun(actionKey);
      this.logger.error('Could not send action event (outer): ', e);
      return e instanceof Error ? e : new Error(String(e));
    }
  }

  private retryAfterMs(error: unknown, actionId: string): number | undefined {
    if (!(error instanceof RetryAfterError)) {
      return undefined;
    }

    if (!supportsRetryAfter(this.engineVersion)) {
      this.logger.warn(
        `RetryAfterError requires engine >= ${MinEngineVersion.RETRY_AFTER} ` +
          `(connected: ${this.engineVersion ?? 'unknown'}). Task ${actionId} threw it, so the engine ` +
          `will handle the failure with the task's retry policy instead of the requested delay.`
      );
    }

    return error.afterMs;
  }

  private async decryptTaskInput(
    input: unknown,
    context: Context<any, any>,
    taskRunExternalId: string,
    workflowName: string
  ): Promise<unknown> {
    const { payloadEncryptor } = context;

    if (payloadEncryptor && !isEncryptedPayload(input) && Object.keys(input ?? {}).length > 0) {
      this.logger.warn(
        `\`${workflowName}\` sets \`encryptPayloads: true\`, but this run's input was sent in plain text. ` +
          'Only inputs sent through a workflow or task object declared with `encryptPayloads: true` are encrypted.'
      );
    }

    const decryptedInput = await decryptPayloadIfEncrypted(input, payloadEncryptor);

    if (payloadEncryptor) {
      context.outputKeyNamesByTaskRunExternalId[taskRunExternalId] =
        await payloadEncryptor.getKeyName(decryptedInput);
    }

    return decryptedInput;
  }

  private async encryptOutputIfEnabled(
    output: unknown,
    context: Context<any, any>,
    taskRunExternalId: string
  ): Promise<unknown> {
    const { payloadEncryptor } = context;

    if (!payloadEncryptor || !output) {
      return output;
    }

    let serializedOutput: string;
    try {
      serializedOutput = serializePayload(output);
    } catch (e) {
      // The worker sends the message and stack of this error to the engine in plain text, and a
      // serialization error can quote the keys of the value it failed on.
      throw new HatchetError(
        `Failed to serialize task output: ${e instanceof Error ? e.name : typeof e}. The message is omitted because the payload is encrypted.`
      );
    }

    const keyName = context.outputKeyNamesByTaskRunExternalId[taskRunExternalId];

    if (keyName === undefined) {
      throw new HatchetError(
        `Failed to encrypt task output: no key was chosen from the input of task run ${taskRunExternalId}.`
      );
    }

    try {
      return await payloadEncryptor.encrypt(serializedOutput, keyName);
    } catch (e) {
      throw new HatchetError(`Failed to encrypt task output: ${getErrorMessage(e)}`);
    }
  }

  getStepActionEvent(
    action: Action,
    eventType: StepActionEventType,
    shouldNotRetry: boolean,
    payload: any = '',
    retryCount: number = 0
  ): StepActionEvent {
    return {
      workerId: this.name,
      jobId: action.jobId,
      jobRunId: action.jobRunId,
      taskId: action.taskId,
      taskRunExternalId: action.taskRunExternalId,
      actionId: action.actionId,
      eventTimestamp: new Date(),
      eventType,
      eventPayload: serializePayload(payload),
      shouldNotRetry,
      retryCount,
    };
  }

  /**
   * Handles a START_BATCH action: invokes the registered batch task handler once with
   * every buffered item, then reports completion/failure back per-member (or, for
   * broadcast batch tasks, the same result for every member) via sendBatchActionEvent.
   */
  async handleStartBatch(action: Action): Promise<Error | undefined> {
    const { actionId, taskName } = action;
    const memberIds = batchMemberIds(action.actionPayload);

    this.client.dispatcher
      .sendBatchActionEvent(
        this.getBatchActionEvent(
          action,
          StepActionEventType.STEP_EVENT_TYPE_STARTED,
          memberIds.map((id) => ({ taskRunExternalId: id, eventPayload: '' }))
        )
      )
      .catch((e) => {
        this.logger.error(`Could not send batch started event: ${e.message}`);
      });

    const step = this.action_registry[actionId];

    if (!step) {
      this.logger.error(`Registered actions: '${Object.keys(this.action_registry).join(', ')}'`);
      this.logger.error(`Could not find step '${actionId}'`);
      return;
    }

    try {
      const context = new Context(action, this.client, this);
      const result = await step(context);

      // If the handler cancelled the batch (ctx.cancel()), a CANCELLED batch event
      // covering every member was already sent from within cancel() itself. Don't also
      // send a COMPLETED event for the same members afterward — matches the Python SDK's
      // `if context.is_cancelled: return` guard in its batch runner.
      if (context.cancelled) {
        return undefined;
      }

      await this.sendBatchCompleted(action, result, context);
      return undefined;
    } catch (e: any) {
      this.logger.error(taskRunLog(taskName, actionId, `batch failed: ${e.message}`));
      if (e.stack) {
        this.logger.error(e.stack);
      }

      await this.sendBatchFailureForAll(action, memberIds, e);
      return e instanceof Error ? e : new Error(String(e));
    }
  }

  /**
   * Reports the result of a successful batch handler invocation. result is expected to be
   * a Record<string, any> keyed by batch member id; each member's output is serialized
   * independently so that one member's serialization failure does not fail the whole
   * batch.
   */
  private async sendBatchCompleted(
    action: Action,
    result: any,
    context: Context<any, any>
  ): Promise<void> {
    if (typeof result !== 'object' || result === null || Array.isArray(result)) {
      await this.sendBatchFailureForAll(
        action,
        Object.keys(result ?? {}),
        new Error('batch task handler did not return a valid per-member result map')
      );
      return;
    }

    const completedItems: { taskRunExternalId: string; eventPayload: string }[] = [];
    const failedItems: { taskRunExternalId: string; eventPayload: string }[] = [];

    for (const [id, output] of Object.entries(result)) {
      try {
        completedItems.push({
          taskRunExternalId: id,
          eventPayload: serializePayload(await this.encryptOutputIfEnabled(output, context, id)),
        });
      } catch (e: any) {
        failedItems.push({
          taskRunExternalId: id,
          eventPayload: JSON.stringify({ message: e.message }),
        });
      }
    }

    if (completedItems.length > 0) {
      await this.client.dispatcher.sendBatchActionEvent(
        this.getBatchActionEvent(
          action,
          StepActionEventType.STEP_EVENT_TYPE_COMPLETED,
          completedItems
        )
      );
    }

    if (failedItems.length > 0) {
      await this.client.dispatcher.sendBatchActionEvent(
        this.getBatchActionEvent(action, StepActionEventType.STEP_EVENT_TYPE_FAILED, failedItems)
      );
    }
  }

  /** Fails every member of the batch uniformly, e.g. when the handler itself throws. */
  private async sendBatchFailureForAll(
    action: Action,
    memberIds: string[],
    error: any
  ): Promise<void> {
    const payload = JSON.stringify({ message: error?.message, stack: error?.stack });
    const retryAfterMs = this.retryAfterMs(error, action.actionId);
    const items = memberIds.map((id) => ({
      taskRunExternalId: id,
      eventPayload: payload,
      retryAfterMs,
    }));

    try {
      await this.client.dispatcher.sendBatchActionEvent(
        this.getBatchActionEvent(action, StepActionEventType.STEP_EVENT_TYPE_FAILED, items)
      );
    } catch (e: any) {
      this.logger.error(`Could not send batch failed event: ${e.message}`);
    }
  }

  getBatchActionEvent(
    action: Action,
    eventType: StepActionEventType,
    items: { taskRunExternalId: string; eventPayload: string; retryAfterMs?: number }[]
  ): BatchActionEvent {
    return {
      workerId: this.name,
      jobId: action.jobId,
      actionId: action.actionId,
      batchId: action.batchId,
      eventTimestamp: new Date(),
      eventType,
      items,
    };
  }

  getGroupKeyActionEvent(
    action: Action,
    eventType: GroupKeyActionEventType,
    payload: any = ''
  ): GroupKeyActionEvent {
    if (!action.getGroupKeyRunId) {
      throw new HatchetError('No group key run id provided');
    }
    return {
      workerId: this.name,
      workflowRunId: action.workflowRunId,
      getGroupKeyRunId: action.getGroupKeyRunId,
      actionId: action.actionId,
      eventTimestamp: new Date(),
      eventType,
      eventPayload: JSON.stringify(payload),
    };
  }

  /**
   * @important This method is instrumented by HatchetInstrumentor._patchHandleCancelStepRun.
   * Keep the signature in sync with the instrumentor wrapper.
   */
  async handleCancelStepRun(action: Action) {
    const { taskRunExternalId, taskName } = action;
    const actionKey = action.key;

    try {
      const future = this.futures[actionKey];
      const context = this.contexts[actionKey];

      const cancelErr = new TaskRunTerminatedError('cancelled', 'Cancelled by worker');
      if (context && context.abortController) {
        context.abortController.abort(cancelErr);
      }

      if (future) {
        const start = Date.now();
        const warningThresholdMs = this.client.config.cancellation_warning_threshold ?? 300;
        const gracePeriodMs = this.client.config.cancellation_grace_period ?? 1000;
        const warningMs = Math.max(0, warningThresholdMs);
        const graceMs = Math.max(0, gracePeriodMs);

        // Ensure cancelling this future doesn't create an unhandled rejection in cases
        // where the main action handler isn't currently awaiting `future.promise`.
        future.promise.catch(() => undefined);

        // Cancel the future (rejects the wrapper); user code must still cooperate with AbortSignal.
        future.cancel(CancellationReason.CANCELLED_BY_WORKER);

        // Track completion of the underlying work (not the cancelable wrapper).
        // Ensure this promise never throws into our supervision flow.
        const completion = (future.inner ?? future.promise).catch(() => undefined);

        // Wait until warning threshold, then log if still running.
        if (warningMs > 0) {
          const winner = await Promise.race([
            completion.then(() => 'done' as const),
            sleep(warningMs).then(() => 'warn' as const),
          ]);

          if (winner === 'warn') {
            const milliseconds = Date.now() - start;
            this.logger.warn(
              `Cancellation: task run ${taskRunExternalId} has not cancelled after ${milliseconds}ms. Consider checking for blocking operations. ` +
                `See https://docs.hatchet.run/home/cancellation`
            );
          }
        }

        // Wait until grace period (total), then log if still running.
        const elapsedMs = Date.now() - start;
        const remainingMs = graceMs - elapsedMs;
        const winner = await Promise.race([
          completion.then(() => 'done' as const),
          sleep(Math.max(0, remainingMs)).then(() => 'grace' as const),
        ]);

        if (winner === 'done') {
          this.logger.info(taskRunLog(taskName, taskRunExternalId, 'cancelled'));
        } else {
          const totalElapsedMs = Date.now() - start;
          this.logger.error(
            `Cancellation: task run ${taskRunExternalId} still running after cancellation grace period ` +
              `${totalElapsedMs}ms.\n` +
              `JavaScript cannot force-kill user code; see: https://docs.hatchet.run/home/cancellation`
          );
        }
      }
    } catch (e: any) {
      this.logger.error(
        `Cancellation: error while supervising cancellation for task run ${taskRunExternalId}: ${e?.message || e}`
      );
    } finally {
      this.cleanupRun(actionKey);
    }
  }

  async stop() {
    await this.exitGracefully(false);
  }

  async exitGracefully(handleKill: boolean) {
    // Signals and an explicit stop must await the same eviction and listener teardown.
    this.shutdownPromise ??= this.shutdown();
    await this.shutdownPromise;

    if (handleKill) {
      this.logger.info('Exiting hatchet worker...');
      process.exit(0);
    }
  }

  private async shutdown(): Promise<void> {
    this.killing = true;
    this.setStatus(workerStatus.UNHEALTHY);

    this.logger.info('Starting to exit...');

    // Pause the worker on the server so it stops receiving new task assignments
    // before we evict waiting durable runs, mirroring Python's pause_task_assignment().
    if (this.workerId) {
      try {
        await this.client.workers.pause(this.workerId);
      } catch (e: any) {
        this.logger.error(`Could not pause worker: ${e.message}`);
      }
    }

    // Snapshot before evicting: eviction cancels a waiting task's cancelable wrapper, and
    // handleStartStepRun's `finally` removes it from `futures` while its underlying work is still
    // winding down. Building the drain list afterwards would skip every task that was already
    // waiting when shutdown began.
    const inFlightWork = Object.values(this.futures).map(({ inner }) => inner);

    if (this.evictionManager) {
      try {
        const evicted = await this.evictionManager.evictAllWaiting();
        if (evicted > 0) {
          this.logger.info(`Evicted ${evicted} waiting durable run(s) during shutdown`);
        }
      } catch (e: any) {
        this.logger.error(`Could not evict waiting runs: ${e.message}`);
      }
    }

    this.logger.info('Gracefully exiting hatchet worker, running tasks will attempt to finish...');

    // Awaits the underlying work rather than the cancelable wrapper, which rejects as soon as a
    // cancellation arrives while the task is still winding down. Tasks assigned between the
    // snapshot and the pause taking effect are picked up from the live map.
    await Promise.allSettled([
      ...inFlightWork,
      ...Object.values(this.futures).map(({ inner }) => inner),
    ]);

    this.logger.info('Successfully finished pending tasks.');

    // The durable listener stays up while tasks drain: stopping it earlier rejects every pending
    // wait registration with "DurableListener stopped", which surfaces as a task failure instead
    // of the eviction those tasks get above.
    try {
      await this.client.durableListener.stop();
    } catch (e: any) {
      this.logger.error(`Could not stop durable listener: ${e.message}`);
    }

    // Unregistering closes the action stream and stops the heartbeat, so it has to wait until
    // the running tasks are done. Stopping the heartbeat earlier lets the engine treat the worker
    // as dead and reassign tasks that are about to complete, and closing the stream earlier makes
    // the engine reject every heartbeat sent while those tasks finish.
    try {
      await this.listener?.unregister();
    } catch (e: any) {
      this.logger.error(`Could not unregister listener: ${e.message}`);
    }

    if (this.healthServer) {
      try {
        await this.healthServer.stop();
      } catch (e: any) {
        this.logger.error(`Could not stop health server: ${e.message}`);
      }
    }
  }

  /**
   * Creates an action listener by registering the worker with the dispatcher.
   * Override in subclasses to change registration behavior (e.g. legacy engines).
   */
  protected async createListener(): Promise<ActionListener> {
    return this.client.dispatcher.getActionListener({
      workerName: this.name,
      services: ['default'],
      actions: Object.keys(this.action_registry),
      slotConfig: this.slotConfig,
      labels: this.labels,
    });
  }

  async start() {
    if (this.killing) {
      return;
    }
    this.setStatus(workerStatus.STARTING);

    if (this.healthServer) {
      try {
        await this.healthServer.start();
        if (this.killing) {
          await this.shutdownPromise;
          await this.healthServer.stop();
          return;
        }
      } catch (e: any) {
        this.logger.error(`Could not start health server: ${e.message}`);
        this.setStatus(workerStatus.UNHEALTHY);
        return;
      }
    }

    // ensure all workflows are registered
    await Promise.all(this.registeredWorkflowPromises);

    if (this.killing || Object.keys(this.action_registry).length === 0) {
      return;
    }

    try {
      const listener = await this.createListener();
      if (this.killing) {
        // Shutdown cannot clean up a listener that registration has not returned yet.
        await listener.unregister();
        return;
      }
      this.listener = listener;

      this.workerId = this.listener.workerId;
      this.setStatus(workerStatus.HEALTHY);

      const generator = this.listener.actions();

      this.logger.info(`Worker ${this.name} listening for actions`);

      for await (const action of generator) {
        const receivedType = actionMap(action.actionType);

        this.logger.info(taskRunLog(action.taskName, action.taskRunExternalId, `${receivedType}`));

        void this.handleAction(action);
      }
    } catch (e: any) {
      this.setStatus(workerStatus.UNHEALTHY);
      if (this.killing) {
        this.logger.info(`Exiting worker, ignoring error: ${e.message}`);
        return;
      }
      this.logger.error(`Could not run worker: ${e.message}`);
      throw new HatchetError(`Could not run worker: ${e.message}`);
    }
  }

  async handleAction(action: Action) {
    const type = actionTypeFromJSON(action.actionType) || ActionType.START_STEP_RUN;
    switch (type) {
      case ActionType.START_STEP_RUN:
        return this.handleStartStepRun(action);
      case ActionType.START_BATCH:
        return this.handleStartBatch(action);
      case ActionType.CANCEL_STEP_RUN:
        return this.handleCancelStepRun(action);
      case ActionType.START_GET_GROUP_KEY:
        this.logger.error(
          `Worker ${this.name} received unsupported action type START_GET_GROUP_KEY, please upgrade to V1...`
        );
        return Promise.resolve();
      case ActionType.UNRECOGNIZED:
        this.logger.error(
          `Worker ${this.name} received unrecognized action type ${action.actionType}`
        );
        return Promise.resolve();
      default: {
        const _: never = type;
        throw new Error(`Unhandled action type: ${_}`);
      }
    }
  }

  async upsertLabels(labels: WorkerLabels) {
    this.labels = labels;

    if (!this.workerId) {
      this.logger.warn('Worker not registered.');
      return this.labels;
    }

    this.client.dispatcher.upsertWorkerLabels(this.workerId, labels);

    return this.labels;
  }
}

/**
 * Decodes the buffered items of a batch task's START_BATCH action into a Record keyed by
 * each buffered item's task-run external id, mapping to that item's input. The wire shape
 * of actionPayload for a START_BATCH action is
 * `{ "<taskRunExternalId>": { "payload": { "input": {...}, ... }, "workflow_run_id": "..." }, ... }`,
 * distinct from the flat single-input shape used by START_STEP_RUN actions.
 */
function decodeBatchItems(actionPayload: string): Record<string, any> {
  const parsed = parseBatchPayload(actionPayload);

  return Object.fromEntries(
    Object.entries(parsed).map(([id, item]) => [id, item?.payload?.input ?? {}])
  );
}

function batchMemberIds(actionPayload: string): string[] {
  return Object.keys(parseBatchPayload(actionPayload));
}

function parseBatchPayload(actionPayload: string): Record<string, any> {
  if (!actionPayload) {
    return {};
  }

  try {
    const parsed = JSON.parse(actionPayload);
    return typeof parsed === 'object' && parsed !== null ? parsed : {};
  } catch {
    return {};
  }
}
