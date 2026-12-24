/**
 * A `DynamicDagDeclaration` is a DAG of standalone tasks that workers have already registered,
 * built at runtime with `hatchet.dynamicDag(...)`.
 * @module DynamicDag
 */
import HatchetError from '@util/errors/hatchet-error';
import { CreateWorkflowVersionRequest, DynamicDag } from '@hatchet/protoc/v1/workflows';
import { applyNamespace } from '@hatchet/util/apply-namespace';
import { IHatchetClient } from './client/client.interface';
import { workflowToProto } from './client/worker/workflow-proto';
import { MinEngineVersion, supportsDynamicDags } from './client/worker/engine-version';
import { Conditions } from './conditions';
import { taskConditionsToPb } from './conditions/transformer';
import { BaseWorkflowDeclaration, TaskWorkflowDeclaration } from './declaration';
import { InputType, JsonObject, OutputType, UnknownInputType } from './types';

export async function checkEngineSupportsDynamicDags(client: IHatchetClient): Promise<void> {
  const engineVersion = await client.getEngineVersion();
  if (!supportsDynamicDags(engineVersion)) {
    throw new HatchetError(
      `Dynamic DAGs require engine >= ${MinEngineVersion.DYNAMIC_DAG} ` +
        `(connected: ${engineVersion ?? 'unknown'}). Please upgrade your Hatchet engine.`
    );
  }
}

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
 * once with `create`, then either save the created DAG's `workflowId` and fetch it later with
 * `hatchet.dynamicDags.get`, or save `toJson` and rebuild it later without calling Hatchet with
 * `hatchet.dynamicDags.fromJson`. Either way it can be run, scheduled, or have its runs listed like any
 * other workflow. Every run's input is passed to each task, and a run's result is each task's output
 * keyed by task name (see `getTaskOutput`).
 *
 * Create these with `hatchet.dynamicDag`, `hatchet.dynamicDags.get`, or `hatchet.dynamicDags.fromJson`.
 */
export class DynamicDagDeclaration<
  I extends InputType = UnknownInputType,
> extends BaseWorkflowDeclaration<I, Record<string, JsonObject>> {
  /** The request this DAG is created from, and that Hatchet stores it as. */
  readonly request: CreateWorkflowVersionRequest;

  /** The DAG's workflow id, which is undefined until the DAG has been created. */
  readonly workflowId: string | undefined;

  private readonly standaloneTasks: StandaloneTask<I>[];

  constructor(
    request: CreateWorkflowVersionRequest,
    standaloneTasks: StandaloneTask<I>[],
    client: IHatchetClient,
    workflowId?: string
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
    this.workflowId = workflowId;
  }

  /**
   * Register this DAG with Hatchet so it can be run. Every task must already be registered by a
   * worker. Replaces the DAG if a dynamic DAG with this name already exists, and throws if the name belongs to any other workflow.
   * @returns The DAG as Hatchet stored it, whose `workflowId` or `toJson` can be saved to rebuild it later.
   */
  async create(): Promise<DynamicDagDeclaration<I>> {
    const client = this.client!;
    await checkEngineSupportsDynamicDags(client);
    const response = await client.admin.createDynamicDag(this.request);

    return new DynamicDagDeclaration(
      this.request,
      this.standaloneTasks,
      client,
      response.workflowId
    );
  }

  /**
   * Serialize this created DAG so it can be saved and rebuilt later with `hatchet.dynamicDags.fromJson`.
   * @returns The DAG and its `workflowId` as JSON.
   * @throws If the DAG has not been created.
   */
  toJson(): string {
    if (!this.workflowId) {
      throw new HatchetError('only a created dynamic dag can be serialized');
    }

    return JSON.stringify(
      DynamicDag.toJSON({ dag: this.request, workflowId: this.workflowId, workflowVersionId: '' })
    );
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

  const taskNames = new Set(tasks.map((t) => t.task.name));

  if (taskNames.size !== tasks.length) {
    throw new HatchetError('a task can only appear once in a dynamic dag');
  }

  for (const { task, parents = [] } of tasks) {
    for (const parent of parents) {
      if (!taskNames.has(parent.name)) {
        throw new HatchetError(
          `task '${task.name}' has parent '${parent.name}', which is not in the dynamic dag`
        );
      }
    }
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
  return dynamicDagFromProto(DynamicDag.fromJSON(JSON.parse(dagJson)), tasks, client);
}

export function dynamicDagFromProto<I extends InputType>(
  response: DynamicDag,
  tasks: StandaloneTask<I>[],
  client: IHatchetClient
): DynamicDagDeclaration<I> {
  const { dag } = response;

  if (!dag) {
    throw new HatchetError(`Hatchet returned no dag for dynamic dag ${response.workflowId}`);
  }

  const { namespace } = client.admin.config;
  const taskByAction = new Map(
    tasks.map((task) => [workflowToProto(task, { namespace }).tasks[0].action, task])
  );

  const dagTasks = dag.tasks.map((task) => {
    const standalone = taskByAction.get(task.action);

    if (!standalone) {
      throw new HatchetError(
        `the dynamic dag runs task '${task.readableId}' (action '${task.action}'), which is not in \`tasks\``
      );
    }

    return standalone;
  });

  return new DynamicDagDeclaration(dag, dagTasks, client, response.workflowId);
}
