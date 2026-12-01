import { ParentCondition } from '@hatchet/v1/conditions/parent-condition';
import { makeE2EClient } from '../__e2e__/harness';
import { dynamicDagGreet, dynamicDagShout, dynamicDagSkipped } from './workflow';

describe('dynamic-dag-e2e', () => {
  const hatchet = makeE2EClient();

  it('creates, saves, rebuilds, and runs a dynamic DAG', async () => {
    const dag = hatchet.dynamicDag({
      name: 'dynamic-dag',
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

    const saved = created.toJson();

    const rebuilt = hatchet.dynamicDagFromJson(saved, {
      tasks: [dynamicDagGreet, dynamicDagShout, dynamicDagSkipped],
    });
    const result = await rebuilt.run({ name: 'Hatchet' });

    expect(rebuilt.toJson()).toEqual(saved);
    expect(rebuilt.getTaskOutput(result, dynamicDagGreet).message).toBe('Hello, Hatchet!');
    expect(rebuilt.getTaskOutput(result, dynamicDagShout).message).toBe('HELLO, HATCHET!');
    expect(result[dynamicDagSkipped.name]).toEqual({ skipped: true });
  }, 60_000);
});
