import { ParentCondition } from '@hatchet/v1/conditions/parent-condition';
import { makeE2EClient } from '../__e2e__/harness';
import { dynamicDagGreet, dynamicDagShout, dynamicDagSkipped } from './workflow';

describe('dynamic-dag-e2e', () => {
  const hatchet = makeE2EClient();

  it('creates, fetches, rebuilds, and runs a dynamic DAG', async () => {
    const dag = hatchet.dynamicDag({
      name: `dynamic-dag-${crypto.randomUUID()}`,
      tasks: [
        { task: dynamicDagGreet },
        { task: dynamicDagShout, parents: [dynamicDagGreet] },
        {
          task: dynamicDagSkipped,
          parents: [dynamicDagGreet],
          skipIf: [new ParentCondition(dynamicDagGreet, "output.message != ''")],
        },
      ],
    });
    const created = await dag.create();

    const recreated = await dag.create();
    expect(recreated.workflowId).toEqual(created.workflowId);

    const tasks = [dynamicDagGreet, dynamicDagShout, dynamicDagSkipped];

    const fetched = await hatchet.dynamicDags.get(created.workflowId!, { tasks });
    expect(fetched.workflowId).toEqual(created.workflowId);
    expect(fetched.name).toEqual(created.name);

    const rebuilt = hatchet.dynamicDags.fromJson(created.toJson(), { tasks });
    expect(rebuilt.toJson()).toEqual(created.toJson());

    const result = await rebuilt.run({ name: 'Hatchet' });

    expect(rebuilt.getTaskOutput(result, dynamicDagGreet).message).toBe('Hello, Hatchet!');
    expect(rebuilt.getTaskOutput(result, dynamicDagShout).message).toBe('HELLO, HATCHET!');
    expect(result[dynamicDagSkipped.name]).toEqual({ skipped: true });
  }, 60_000);
});
