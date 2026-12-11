/**
 * This is the TypeScript SDK reference, documenting methods available for interacting with Hatchet resources.
 * Check out the [user guide](https://docs.hatchet.run/v1) for an introduction to getting your first tasks running.
 *
 * @module Hatchet TypeScript SDK Reference
 */

import {
  ClientConfig,
  ClientConfigSchema,
  HatchetClientOptions,
  LegacyHatchetClient,
  TaskMiddleware,
  InferMiddlewareBefore,
  AuthHandlerFn,
  InferMiddlewareAfter,
} from '@hatchet/clients/hatchet-client';
import { AxiosRequestConfig } from 'axios';
import WorkflowRunRef from '@hatchet/util/workflow-run-ref';
import api, { Api } from '@hatchet/clients/rest';
import { ConfigLoader } from '@hatchet/util/config-loader';
import { DEFAULT_LOGGER } from '@hatchet/clients/hatchet-client/hatchet-logger';
import { z } from 'zod/v4';
import { EventClient, LogLevel } from '@hatchet/clients/event/event-client';
import { DispatcherClient } from '@hatchet/clients/dispatcher/dispatcher-client';
import { Logger } from '@hatchet/util/logger';
import { RunListenerClient } from '@hatchet/clients/listeners/run-listener/child-listener-client';
import { DurableListenerClient } from '@hatchet/clients/listeners/durable-listener/durable-listener-client';
import { addTokenMiddleware, channelFactory } from '@hatchet/util/grpc-helpers';
import { createNodeTransport, type Transport } from '@hatchet/clients/transport';
import { ChannelCredentials, ClientFactory, createClientFactory } from 'nice-grpc';
import {
  CreateTaskWorkflowOpts,
  CreateWorkflow,
  CreateWorkflowOpts,
  RunOpts,
  BaseWorkflowDeclaration,
  CreateTaskWorkflow,
  WorkflowDeclaration,
  TaskWorkflowDeclaration,
  CreateDurableTaskWorkflow,
  CreateDurableTaskWorkflowOpts,
  CreateBatchTaskWorkflow,
  CreateBatchTaskWorkflowOpts,
} from '../declaration';
import { BatchTaskFn } from '../task';
import {
  DynamicDagDeclaration,
  DynamicDagTask,
  StandaloneTask,
  dynamicDagFromJson,
  dynamicDagFromProto,
  dynamicDagFromTasks,
} from '../dynamic-dag';
import type { LegacyWorkflow } from '../../legacy/legacy-transformer';
import { getWorkflowName } from '../../legacy/legacy-transformer';
import { IHatchetClient } from './client.interface';
import { CreateWorkerOpts, Worker } from './worker/worker';
import {
  CELClient,
  CronClient,
  FiltersClient,
  LogsClient,
  MetricsClient,
  RatelimitsClient,
  RunsClient,
  ScheduleClient,
  StreamsClient,
  TenantClient,
  WebhooksClient,
  WorkersClient,
  WorkflowsClient,
} from './features';
import {
  InputType,
  OutputType,
  UnknownInputType,
  StrictWorkflowOutputType,
  Resolved,
} from '../types';
import { AdminClient } from './admin';
import { DurableContext } from './worker/context';

type MergeIfNonEmpty<Base, Extra extends Record<string, any>> = keyof Extra extends never
  ? Base
  : Base & Extra;

/**
 * HatchetV1 implements the main client interface for interacting with the Hatchet workflow engine.
 * It provides methods for creating and executing workflows, as well as managing workers.
 *
 * @template GlobalInput - Global input type required by all tasks. Set via `init<T>()`. Defaults to `{}`.
 * @template MiddlewareBefore - Extra fields merged into task input by pre-middleware hooks. Inferred from middleware config.
 * @template MiddlewareAfter - Extra fields merged into task output by post-middleware hooks. Inferred from middleware config.
 */
export class HatchetClient<
  GlobalInput extends Record<string, any> = {},
  GlobalOutput extends Record<string, any> = {},
  MiddlewareBefore extends Record<string, any> = {},
  MiddlewareAfter extends Record<string, any> = {},
> implements IHatchetClient {
  private _v0: LegacyHatchetClient | undefined;
  _api: Api;
  _listener: RunListenerClient;
  private _options: HatchetClientOptions | undefined;
  private _axiosConfig: AxiosRequestConfig | undefined;
  private _clientFactory: ClientFactory;
  private _credentials: ChannelCredentials;
  private _transport: Transport;

  /**
   * @deprecated v0 client will be removed in a future release, please upgrade to v1
   * @hidden
   */
  get v0() {
    if (!this._v0) {
      // The legacy facade shares this client's unary transport rather than building its own.
      this._v0 = new LegacyHatchetClient(
        this._config,
        { ...this._options, transport: this._transport },
        this._axiosConfig,
        this.runs,
        this._listener,
        this.events,
        this.dispatcher,
        this.logger,
        this.durableListener
      );
    }
    return this._v0;
  }

  /** The tenant ID for the Hatchet client */
  tenantId: string;

  logger: Logger;

  /**
   * Creates a new Hatchet client instance.
   * @param config - Optional configuration for the client
   * @param options - Optional client options
   * @param axiosConfig - Optional Axios configuration for HTTP requests
   * @internal
   */
  constructor(
    config?: Partial<ClientConfig>,
    options?: HatchetClientOptions,
    axiosConfig?: AxiosRequestConfig
  ) {
    try {
      const loaded = ConfigLoader.loadClientConfig(config, {
        path: options?.config_path,
      });

      const valid = ClientConfigSchema.parse(loaded);

      let logConstructor = config?.logger;

      if (logConstructor == null) {
        logConstructor = DEFAULT_LOGGER;
      }

      const clientConfig = {
        ...valid,
        logger: logConstructor,
      };

      this._config = clientConfig;

      this.tenantId = clientConfig.tenant_id;
      this.logger = clientConfig.logger('HatchetClient', clientConfig.log_level);
      this._api = api(clientConfig.api_url, clientConfig.token, axiosConfig);

      this._clientFactory = createClientFactory().use(addTokenMiddleware(this.config.token));
      this._credentials =
        options?.credentials ?? ConfigLoader.createCredentials(this.config.tls_config);
      this._transport = options?.transport ?? createNodeTransport(this.config);

      this._listener = new RunListenerClient(
        this.config,
        channelFactory(this.config, this._credentials),
        this._clientFactory,
        this.api
      );

      this._options = options;
      this._axiosConfig = axiosConfig;
    } catch (e) {
      if (e instanceof z.ZodError) {
        throw new Error(`Invalid client config: ${e.message}`, { cause: e });
      }
      throw e;
    }

    try {
      this.tenant
        .get()
        .then((tenant) => {
          if (tenant.version !== 'V1') {
            this.config
              .logger('client-init', LogLevel.INFO)
              .warn(
                '🚨⚠️‼️ YOU ARE USING A V0 ENGINE WITH A V1 SDK, WHICH IS NOT SUPPORTED. PLEASE UPGRADE YOUR ENGINE TO V1.🚨⚠️‼️'
              );
          }
        })
        .catch(() => {
          // Do nothing here
        });
    } catch {
      // Do nothing here
    }
  }

  /**
   * Static factory method to create a new Hatchet client instance.
   * @template T - Global input type required by all tasks created from this client. Defaults to `{}`.
   * @template U - Global output type required by all tasks created from this client. Defaults to `{}`.
   * @param config - Optional configuration for the client.
   * @param options - Optional client options.
   * @param axiosConfig - Optional Axios configuration for HTTP requests.
   * @returns A new Hatchet client instance. Chain `.withMiddleware()` to attach typed middleware.
   * @internal
   */
  static init<T extends Record<string, any> = {}, U extends Record<string, any> = {}>(
    config?: Omit<Partial<ClientConfig>, 'middleware'>,
    options?: HatchetClientOptions,
    axiosConfig?: AxiosRequestConfig
  ): HatchetClient<T, U> {
    return new HatchetClient(config, options, axiosConfig) as unknown as HatchetClient<T, U>;
  }

  /**
   * Attaches middleware to this client and returns a re-typed instance
   * with inferred pre/post middleware types.
   *
   * Use this after `init<T, U>()` to get full middleware return-type inference
   * that TypeScript can't provide when global types are explicitly set on `init`.
   * @internal
   */
  withMiddleware<
    const M extends TaskMiddleware<
      Resolved<GlobalInput, MiddlewareBefore>,
      Resolved<GlobalOutput, MiddlewareAfter>
    >,
  >(
    middleware: M
  ): HatchetClient<
    GlobalInput,
    GlobalOutput,
    MiddlewareBefore & InferMiddlewareBefore<M>,
    MiddlewareAfter & InferMiddlewareAfter<M>
  > {
    const existing: TaskMiddleware = (this._config as any).middleware || {};
    const toArray = <T>(v: T | readonly T[] | undefined): T[] => {
      if (v == null) {
        return [];
      }
      if (Array.isArray(v)) {
        return [...v];
      }
      return [v as T];
    };

    (this._config as any).middleware = {
      before: [...toArray(existing.before), ...toArray(middleware.before)],
      after: [...toArray(existing.after), ...toArray(middleware.after)],
    };

    return this as unknown as HatchetClient<
      GlobalInput,
      GlobalOutput,
      MiddlewareBefore & InferMiddlewareBefore<M>,
      MiddlewareAfter & InferMiddlewareAfter<M>
    >;
  }

  /**
   * Marks every workflow declared on the returned client as requiring auth and runs `handler`
   * on the worker before each task, ahead of any middleware. Only a sandbox granted access can
   * trigger workflows registered this way, and the handler's result overwrites same-named input keys.
   */
  withAuth<P extends Record<string, any>>(
    handler: AuthHandlerFn<P>
  ): HatchetClient<GlobalInput, GlobalOutput, MiddlewareBefore & P, MiddlewareAfter> {
    this._config.authHandler = handler;
    this._config.requiresAuth = true;

    return this as unknown as HatchetClient<
      GlobalInput,
      GlobalOutput,
      MiddlewareBefore & P,
      MiddlewareAfter
    >;
  }

  private _config: ClientConfig;

  get config() {
    return this._config;
  }

  /**
   * Creates a new workflow definition.
   * @template I - The input type for the workflow
   * @template O - The return type of the workflow
   * @param options - Configuration options for creating the workflow
   * @returns A new Workflow instance
   * @note It is possible to create an orphaned workflow if no client is available using @hatchet/client CreateWorkflow
   */
  workflow<I extends InputType = UnknownInputType, O extends StrictWorkflowOutputType = {}>(
    options: CreateWorkflowOpts
  ): WorkflowDeclaration<I, O, Resolved<GlobalInput, MiddlewareBefore>> {
    return CreateWorkflow<I, O>(options, this) as WorkflowDeclaration<
      I,
      O,
      Resolved<GlobalInput, MiddlewareBefore>
    >;
  }

  /**
   * Creates a new task workflow.
   * Types can be explicitly specified as generics or inferred from the function signature.
   * @template I The input type for the task
   * @template O The output type of the task
   * @param options Task configuration options
   * @returns A TaskWorkflowDeclaration instance
   */
  task<I extends InputType = UnknownInputType, O extends OutputType = void>(
    options: CreateTaskWorkflowOpts<
      I & Resolved<GlobalInput, MiddlewareBefore>,
      MergeIfNonEmpty<O, GlobalOutput>
    >
  ): TaskWorkflowDeclaration<I, O, GlobalInput, GlobalOutput, MiddlewareBefore, MiddlewareAfter>;

  /**
   * Creates a new task workflow with types inferred from the function parameter.
   * @template Fn The type of the task function with input and output extending JsonObject
   * @param options Task configuration options with function that defines types
   * @returns A TaskWorkflowDeclaration instance with inferred types
   */
  task<
    Fn extends (input: I, ctx?: any) => O | Promise<O>,
    I extends InputType = Parameters<Fn>[0] | UnknownInputType,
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
    } & Omit<CreateTaskWorkflowOpts<I, O>, 'fn'>
  ): TaskWorkflowDeclaration<I, O, GlobalInput, GlobalOutput, MiddlewareBefore, MiddlewareAfter>;

  /**
   * Implementation of the task method.
   */
  task(options: any): TaskWorkflowDeclaration<any, any> {
    return CreateTaskWorkflow(options, this);
  }

  /**
   * Creates a new batch task workflow. Batch tasks buffer concurrent runs until Hatchet
   * flushes the batch (size reached or flush interval), then invoke the handler once with
   * all buffered inputs keyed by each run's task-run external id. The handler must return
   * a Record mapping each id to its output, or set `batch.broadcastOutput` to return the
   * same result to all callers. retries is always forced to 0 for batch tasks.
   *
   * Preview: batch tasks are in beta and may change in future releases.
   * @template I The input type for the batch task
   * @template O The output type of the batch task
   * @param options Batch task configuration options
   * @returns A TaskWorkflowDeclaration instance
   */
  batchTask<I extends InputType = UnknownInputType, O extends OutputType = void>(
    options: CreateBatchTaskWorkflowOpts<
      I & Resolved<GlobalInput, MiddlewareBefore>,
      MergeIfNonEmpty<O, GlobalOutput>
    >
  ): TaskWorkflowDeclaration<I, O, GlobalInput, GlobalOutput, MiddlewareBefore, MiddlewareAfter>;

  /**
   * Creates a new batch task workflow with types inferred from the function parameter.
   * @template Fn The type of the batch task function
   * @param options Batch task configuration options with function that defines types
   * @returns A TaskWorkflowDeclaration instance with inferred types
   */
  batchTask<
    Fn extends BatchTaskFn<I, O>,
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
      batch: CreateBatchTaskWorkflowOpts<I, O>['batch'];
    } & Omit<CreateBatchTaskWorkflowOpts<I, O>, 'fn' | 'batch'>
  ): TaskWorkflowDeclaration<I, O, GlobalInput, GlobalOutput, MiddlewareBefore, MiddlewareAfter>;

  /**
   * Implementation of the batchTask method.
   */
  batchTask(options: any): TaskWorkflowDeclaration<any, any> {
    return CreateBatchTaskWorkflow(options, this);
  }

  /**
   * Creates a new durable task workflow.
   * Types can be explicitly specified as generics or inferred from the function signature.
   * @template I The input type for the durable task
   * @template O The output type of the durable task
   * @param options Durable task configuration options
   * @returns A TaskWorkflowDeclaration instance for a durable task
   */
  durableTask<I extends InputType, O extends OutputType>(
    options: CreateDurableTaskWorkflowOpts<
      I & Resolved<GlobalInput, MiddlewareBefore>,
      MergeIfNonEmpty<O, GlobalOutput>
    >
  ): TaskWorkflowDeclaration<I, O, GlobalInput, GlobalOutput, MiddlewareBefore, MiddlewareAfter>;

  /**
   * Creates a new durable task workflow with types inferred from the function parameter.
   * @template Fn The type of the durable task function with input and output extending JsonObject
   * @param options Durable task configuration options with function that defines types
   * @returns A TaskWorkflowDeclaration instance with inferred types
   */
  durableTask<
    Fn extends (input: I, ctx: DurableContext<I>) => O | Promise<O>,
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
    } & Omit<CreateDurableTaskWorkflowOpts<I, O>, 'fn'>
  ): TaskWorkflowDeclaration<I, O, GlobalInput, GlobalOutput, MiddlewareBefore, MiddlewareAfter>;

  /**
   * Implementation of the durableTask method.
   */
  durableTask(options: any): TaskWorkflowDeclaration<any, any> {
    return CreateDurableTaskWorkflow(options, this);
  }

  /**
   * Defines a DAG of standalone tasks that workers have already registered. Call `create` on the
   * result to register it, then save the created DAG's `workflowId` to fetch it later with
   * `getDynamicDag`, or its `toJson` to rebuild it later with `dynamicDagFromJson`.
   * @template I The input type of the DAG. Every task must take this input, since each run's input is passed to every task.
   * @param options.name The name of the DAG.
   * @param options.tasks The standalone tasks in the DAG, each with its parents and conditions.
   * @returns The DynamicDagDeclaration, which can be created, run, scheduled, and so on.
   */
  dynamicDag<I extends InputType>(options: {
    name: string;
    tasks: DynamicDagTask<I>[];
  }): DynamicDagDeclaration<I> {
    return dynamicDagFromTasks(options.name, options.tasks, this);
  }

  /**
   * Fetches a DynamicDagDeclaration by the `workflowId` of the DAG `create` returned, to run,
   * schedule, or list runs of it.
   * @param workflowId The `workflowId` of the created DAG.
   * @param options.tasks The standalone tasks the DAG runs. Throws if the DAG runs a task that is not in this list.
   * @returns The DynamicDagDeclaration.
   */
  async getDynamicDag<I extends InputType>(
    workflowId: string,
    options: { tasks: StandaloneTask<I>[] }
  ): Promise<DynamicDagDeclaration<I>> {
    return dynamicDagFromProto(await this.admin.getDynamicDag(workflowId), options.tasks, this);
  }

  /**
   * Rebuilds a created DynamicDagDeclaration from the output of its `toJson`, without calling
   * Hatchet, to run, schedule, or list runs of it.
   * @param dagJson The output of `DynamicDagDeclaration.toJson`.
   * @param options.tasks The standalone tasks the DAG runs. Throws if the DAG runs a task that is not in this list.
   * @returns The DynamicDagDeclaration.
   */
  dynamicDagFromJson<I extends InputType>(
    dagJson: string,
    options: { tasks: StandaloneTask<I>[] }
  ): DynamicDagDeclaration<I> {
    return dynamicDagFromJson(dagJson, options.tasks, this);
  }

  /**
   * Triggers a workflow run without waiting for completion.
   * @template I - The input type for the workflow
   * @template O - The return type of the workflow
   * @param workflow - The workflow to run, either as a Workflow instance or workflow name
   * @param input - The input data for the workflow
   * @param options - Configuration options for the workflow run
   * @returns A WorkflowRunRef containing the run ID and methods to interact with the run
   */
  async runNoWait<I extends InputType = UnknownInputType, O extends OutputType = void>(
    workflow: BaseWorkflowDeclaration<I, O> | LegacyWorkflow | string,
    input: I,
    options: RunOpts = {}
  ): Promise<WorkflowRunRef<O>> {
    const name = getWorkflowName(workflow);
    return this.admin.runWorkflow<I, O>(name, input, options);
  }

  /**
   * Triggers a workflow run and waits for the result.
   * @template I - The input type for the workflow
   * @template O - The return type of the workflow
   * @param workflow - The workflow to run, either as a Workflow instance or workflow name
   * @param input - The input data for the workflow
   * @alias run
   * @param options - Configuration options for the workflow run
   * @returns A promise that resolves with the workflow result
   */
  async runAndWait<I extends InputType = UnknownInputType, O extends OutputType = void>(
    workflow: BaseWorkflowDeclaration<I, O> | LegacyWorkflow | string,
    input: I,
    options: RunOpts = {}
  ): Promise<O> {
    return this.run<I, O>(workflow, input, options);
  }

  /**
   * Triggers a workflow run and waits for the result.
   * @template I - The input type for the workflow
   * @template O - The return type of the workflow
   * @param workflow - The workflow to run, either as a Workflow instance or workflow name
   * @param input - The input data for the workflow
   * @param options - Configuration options for the workflow run
   * @returns A promise that resolves with the workflow result
   */
  async run<I extends InputType = UnknownInputType, O extends OutputType = void>(
    workflow: BaseWorkflowDeclaration<I, O> | LegacyWorkflow | string,
    input: I,
    options: RunOpts = {}
  ): Promise<O> {
    const run = await this.runNoWait<I, O>(workflow, input, options);
    return run.output as Promise<O>;
  }

  private _cel: CELClient | undefined;

  /**
   * Get the CEL client for debugging CEL expressions
   * @returns A CEL client instance
   * @internal
   */
  get cel() {
    if (!this._cel) {
      this._cel = new CELClient(this);
    }
    return this._cel;
  }

  private _crons: CronClient | undefined;

  /**
   * Get the cron client for creating and managing cron workflow runs
   * @returns A cron client instance
   */
  get crons() {
    if (!this._crons) {
      this._crons = new CronClient(this);
    }
    return this._crons;
  }

  /**
   * Get the cron client for creating and managing cron workflow runs
   * @returns A cron client instance
   * @deprecated use client.crons instead
   * @hidden
   */
  get cron() {
    return this.crons;
  }

  private _scheduled: ScheduleClient | undefined;

  /**
   * Get the schedules client for creating and managing scheduled workflow runs
   * @returns A schedules client instance
   */
  get scheduled() {
    if (!this._scheduled) {
      this._scheduled = new ScheduleClient(this);
    }
    return this._scheduled;
  }

  /**
   * Get the schedule client for creating and managing scheduled workflow runs
   * @returns A schedule client instance
   * @deprecated use client.scheduled instead
   * @hidden
   */
  get schedule() {
    return this.scheduled;
  }

  /**
   * @alias scheduled
   */
  get schedules() {
    return this.scheduled;
  }

  private _dispatcher: DispatcherClient | undefined;

  /**
   * Get the dispatcher client for sending action events and managing worker registration
   * @returns A dispatcher client instance
   * @internal
   */
  get dispatcher() {
    if (!this._dispatcher) {
      this._dispatcher = new DispatcherClient(
        this._config,
        channelFactory(this._config, this._credentials),
        this._clientFactory
      );
    }
    return this._dispatcher;
  }

  private _event: EventClient | undefined;

  /**
   * Get the event client for creating and managing event workflow runs
   * @returns A event client instance
   */
  get events() {
    if (!this._event) {
      this._event = new EventClient(
        this._config,
        channelFactory(this._config, this._credentials),
        this._clientFactory,
        this.api,
        this._transport
      );
    }
    return this._event;
  }

  private _durableListener: DurableListenerClient | undefined;

  /**
   * Get the durable listener client for managing durable event subscriptions
   * @returns A durable listener client instance
   * @internal
   */
  get durableListener() {
    if (!this._durableListener) {
      this._durableListener = new DurableListenerClient(
        this._config,
        channelFactory(this._config, this._credentials),
        this._clientFactory
      );
    }
    return this._durableListener;
  }

  /**
   * Get the run listener client for streaming workflow run results
   * @returns A run listener client instance
   * @internal
   */
  get listener() {
    return this._listener;
  }

  /**
   * The Connect transport the client's unary RPCs go through
   * @internal
   */
  get transport() {
    return this._transport;
  }

  /**
   * @deprecated use client.events instead
   * @hidden
   */
  get event() {
    return this.events;
  }

  private _metrics: MetricsClient | undefined;

  /**
   * Get the metrics client for creating and managing metrics
   * @returns A metrics client instance
   */
  get metrics() {
    if (!this._metrics) {
      this._metrics = new MetricsClient(this);
    }
    return this._metrics;
  }

  private _filters: FiltersClient | undefined;

  /**
   * Get the filters client for creating and managing filters
   * @returns A filters client instance
   */
  get filters() {
    if (!this._filters) {
      this._filters = new FiltersClient(this);
    }
    return this._filters;
  }

  private _tenant: TenantClient | undefined;
  /**
   * Get the tenant client for managing tenants
   * @returns A tenant client instance
   */
  get tenant() {
    if (!this._tenant) {
      this._tenant = new TenantClient(this);
    }
    return this._tenant;
  }

  private _webhooks: WebhooksClient | undefined;

  /**
   * Get the webhooks client for creating and managing webhooks
   * @returns A webhooks client instance
   */
  get webhooks() {
    if (!this._webhooks) {
      this._webhooks = new WebhooksClient(this);
    }
    return this._webhooks;
  }

  private _logs: LogsClient | undefined;

  /**
   * Get the logs client for creating and managing logs
   * @returns A logs client instance
   */
  get logs() {
    if (!this._logs) {
      this._logs = new LogsClient(this);
    }
    return this._logs;
  }

  private _ratelimits: RatelimitsClient | undefined;

  /**
   * Get the rate limits client for creating and managing rate limits
   * @returns A rate limits client instance
   */
  get ratelimits() {
    if (!this._ratelimits) {
      this._ratelimits = new RatelimitsClient(this);
    }
    return this._ratelimits;
  }

  private _runs: RunsClient | undefined;

  /**
   * Get the runs client for creating and managing runs
   * @returns A runs client instance
   */
  get runs() {
    if (!this._runs) {
      this._runs = new RunsClient(this);
    }
    return this._runs;
  }

  private _streams: StreamsClient | undefined;

  /**
   * Get the streams client for publishing to and reading from durable,
   * topic-based streams
   * @returns A streams client instance
   */
  get streams() {
    if (!this._streams) {
      this._streams = new StreamsClient(this);
    }
    return this._streams;
  }

  private _workflows: WorkflowsClient | undefined;

  /**
   * Get the workflows client for creating and managing workflows
   * @returns A workflows client instance
   */
  get workflows() {
    if (!this._workflows) {
      this._workflows = new WorkflowsClient(this);
    }
    return this._workflows;
  }

  /**
   * Get the tasks client for creating and managing tasks
   * @returns A tasks client instance
   */
  get tasks() {
    return this.workflows;
  }

  private _workers: WorkersClient | undefined;

  /**
   * Get the workers client for creating and managing workers
   * @returns A workers client instance
   */
  get workers() {
    if (!this._workers) {
      this._workers = new WorkersClient(this);
    }
    return this._workers;
  }

  /**
   * Get the API client for making HTTP requests to the Hatchet API
   * Note: This is not recommended for general use, but is available for advanced scenarios
   * @returns A API client instance
   */
  get api() {
    return this._api;
  }

  _admin: AdminClient | undefined;

  /**
   * Get the admin client for creating and managing workflows
   * @returns A admin client instance
   * @internal
   */
  get admin() {
    if (!this._admin) {
      this._admin = new AdminClient(this._config, this.api, this.runs, this._transport);
    }
    return this._admin;
  }

  /**
   * Creates a new worker instance for processing workflow tasks.
   * @param options - Configuration options for creating the worker
   * @returns A promise that resolves with a new HatchetWorker instance
   */
  worker(name: string, options?: CreateWorkerOpts | number): Promise<Worker> {
    const opts: CreateWorkerOpts =
      typeof options === 'number' ? { slots: options } : (options ?? {});

    return Worker.create(this, name, opts);
  }

  runRef<T extends Record<string, any> = any>(id: string): WorkflowRunRef<T> {
    return this.runs.runRef(id);
  }
}
