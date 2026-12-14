import { InputType } from '../../types';
import {
  DynamicDagDeclaration,
  StandaloneTask,
  checkEngineSupportsDynamicDags,
  dynamicDagFromJson,
  dynamicDagFromProto,
} from '../../dynamic-dag';
import type { IHatchetClient } from '../client.interface';

/**
 * The dynamic DAGs client is a client for fetching dynamic DAGs created with `hatchet.dynamicDag`,
 * or rebuilding them from saved JSON.
 */
export class DynamicDagsClient {
  private client: IHatchetClient;

  constructor(client: IHatchetClient) {
    this.client = client;
  }

  /**
   * Fetches a DynamicDagDeclaration by the `workflowId` of the DAG `create` returned, to run,
   * schedule, or list runs of it.
   * @param workflowId The `workflowId` of the created DAG.
   * @param options.tasks The standalone tasks the DAG runs. Throws if the DAG runs a task that is not in this list.
   * @returns The DynamicDagDeclaration.
   */
  async get<I extends InputType>(
    workflowId: string,
    options: { tasks: StandaloneTask<I>[] }
  ): Promise<DynamicDagDeclaration<I>> {
    await checkEngineSupportsDynamicDags(this.client);

    return dynamicDagFromProto(
      await this.client.admin.getDynamicDag(workflowId),
      options.tasks,
      this.client
    );
  }

  /**
   * Rebuilds a created DynamicDagDeclaration from the output of its `toJson`, without calling
   * Hatchet, to run, schedule, or list runs of it.
   * @param dagJson The output of `DynamicDagDeclaration.toJson`.
   * @param options.tasks The standalone tasks the DAG runs. Throws if the DAG runs a task that is not in this list.
   * @returns The DynamicDagDeclaration.
   */
  fromJson<I extends InputType>(
    dagJson: string,
    options: { tasks: StandaloneTask<I>[] }
  ): DynamicDagDeclaration<I> {
    return dynamicDagFromJson(dagJson, options.tasks, this.client);
  }
}
