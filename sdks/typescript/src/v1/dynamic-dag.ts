/**
 * A `DynamicDagDeclaration` is a DAG of standalone tasks that workers have already registered,
 * built at runtime with `hatchet.dynamicDag(...)`.
 * @module DynamicDag
 */
import HatchetError from '@util/errors/hatchet-error';
import { CreateWorkflowVersionRequest } from '@hatchet/protoc/v1/workflows';
import { applyNamespace } from '@hatchet/util/apply-namespace';
import { IHatchetClient } from './client/client.interface';
import { workflowToProto } from './client/worker/workflow-proto';
import { Conditions } from './conditions';
import { taskConditionsToPb } from './conditions/transformer';
import { BaseWorkflowDeclaration, TaskWorkflowDeclaration } from './declaration';
import { InputType, JsonObject, OutputType, UnknownInputType } from './types';

export type StandaloneTask<
  I extends InputType,
  O extends OutputType = any,
> = TaskWorkflowDeclaration<I, O, any, any, any, any>;

/**
 * A standalone task in a dynamic DAG, with the standalone tasks it runs after and its conditions.
 */
export type DynamicDagTask<I extends InputType> = {
  /** The standalone task to run. */
  task: StandaloneTask<I>;
  /** The standalone tasks in the same DAG that must finish before this one runs. */
  parents?: StandaloneTask<I>[];
  /** Conditions that must be met before the task runs. */
  waitFor?: Conditions | Conditions[];
  /** Conditions that skip the task. */
  skipIf?: Conditions | Conditions[];
  /** Conditions that cancel the task. */
  cancelIf?: Conditions | Conditions[];
};

/**
 * A DAG of standalone tasks that workers have already registered, built at runtime. Create it
 * once with `create`, save `toJson`, and rebuild it later with `hatchet.dynamicDagFromJson` to run,
 * schedule, or list runs of it like any other workflow. Every run's input is passed to each task,
 * and a run's result is each task's output keyed by task name (see `getTaskOutput`).
 *
 * Create these with `hatchet.dynamicDag` or `hatchet.dynamicDagFromJson`.
 */
export class DynamicDagDeclaration<
  I extends InputType = UnknownInputType,
> extends BaseWorkflowDeclaration<I, Record<string, JsonObject>> {
  /** The request this DAG is created from, and that Hatchet stores it as. */
  readonly request: CreateWorkflowVersionRequest;

  private readonly standaloneTasks: StandaloneTask<I>[];

  constructor(
    request: CreateWorkflowVersionRequest,
    standaloneTasks: StandaloneTask<I>[],
    client: IHatchetClient
  ) {
    if (standaloneTasks.length === 0) {
      throw new HatchetError('a dynamic dag must have at least one task');
    }

    const { namespace } = client.admin.config;

    super(
      {
        name:
          namespace && request.name.startsWith(namespace)
            ? request.name.slice(namespace.length)
            : request.name,
      },
      client
    );

    this.request = request;
    this.standaloneTasks = standaloneTasks;
  }

  /**
   * Register this DAG with Hatchet so it can be run, unless a dynamic DAG with its name already
   * exists. Every task must already be registered by a worker.
   * @returns The DAG Hatchet has stored under this name, which is this one unless it already existed.
   */
  async create(): Promise<DynamicDagDeclaration<I>> {
    const client = this.client!;
    const response = await client.admin.createDynamicDag(this.request);

    if (!response.dag) {
      throw new HatchetError(`Hatchet returned no dag for dynamic dag ${this.request.name}`);
    }

    return dynamicDagFromRequest(response.dag, this.standaloneTasks, client);
  }

  /**
   * Serialize this DAG so it can be saved and rebuilt later with `hatchet.dynamicDagFromJson`.
   */
  toJson(): string {
    return JSON.stringify(CreateWorkflowVersionRequest.toJSON(this.request));
  }

  /**
   * Get one task's output from the result of a run of this DAG.
   * @param result The result of a run of this DAG, as returned by `run`.
   * @param task The standalone task whose output to get.
   * @returns The task's output.
   * @throws If the task is not in this DAG.
   */
  getTaskOutput<O extends OutputType>(
    result: Record<string, JsonObject>,
    task: StandaloneTask<I, O>
  ): O {
    if (!this.standaloneTasks.includes(task)) {
      throw new HatchetError(`${task.name} is not in this dynamic dag`);
    }

    return result[task.name] as O;
  }
}

export function dynamicDagFromTasks<I extends InputType>(
  name: string,
  tasks: DynamicDagTask<I>[],
  client: IHatchetClient
): DynamicDagDeclaration<I> {
  if (tasks.length === 0) {
    throw new HatchetError('a dynamic dag must have at least one task');
  }

  const taskNames = tasks.map((t) => t.task.name);

  if (new Set(taskNames).size !== taskNames.length) {
    throw new HatchetError('a task can only appear once in a dynamic dag');
  }

  const { namespace } = client.admin.config;

  const request = CreateWorkflowVersionRequest.fromPartial({
    name: applyNamespace(name, namespace).toLowerCase(),
    inputJsonSchema: workflowToProto(tasks[0].task, { namespace }).inputJsonSchema,
    tasks: tasks.map((t) => ({
      readableId: t.task.name,
      action: workflowToProto(t.task, { namespace }).tasks[0].action,
      parents: (t.parents ?? []).map((parent) => parent.name),
      conditions: taskConditionsToPb(t, namespace),
    })),
  });

  return new DynamicDagDeclaration(
    request,
    tasks.map((t) => t.task),
    client
  );
}

export function dynamicDagFromJson<I extends InputType>(
  dagJson: string,
  tasks: StandaloneTask<I>[],
  client: IHatchetClient
): DynamicDagDeclaration<I> {
  return dynamicDagFromRequest(
    CreateWorkflowVersionRequest.fromJSON(JSON.parse(dagJson)),
    tasks,
    client
  );
}

function dynamicDagFromRequest<I extends InputType>(
  request: CreateWorkflowVersionRequest,
  tasks: StandaloneTask<I>[],
  client: IHatchetClient
): DynamicDagDeclaration<I> {
  const { namespace } = client.admin.config;
  const taskByAction = new Map(
    tasks.map((task) => [workflowToProto(task, { namespace }).tasks[0].action, task])
  );

  const dagTasks = request.tasks.map((task) => {
    const standalone = taskByAction.get(task.action);

    if (!standalone) {
      throw new HatchetError(
        `the dynamic dag runs task '${task.readableId}' (action '${task.action}'), which is not in \`tasks\``
      );
    }

    return standalone;
  });

  return new DynamicDagDeclaration(request, dagTasks, client);
}
