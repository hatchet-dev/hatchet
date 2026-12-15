import { ParentCondition } from '@hatchet/v1/conditions/parent-condition';
import { hatchet } from '../hatchet-client';
import { dynamicDagGreet, dynamicDagShout, dynamicDagSkipped } from './workflow';

async function main() {
  // > Build a dynamic DAG
  const dag = hatchet.dynamicDag({
    name: 'greeting-dag',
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
  // !!

  // > Create the DAG
  const created = await dag.create();
  // !!

  // > Save and rebuild the DAG
  const saved = created.toJson();

  const rebuilt = hatchet.dynamicDags.fromJson(saved, {
    tasks: [dynamicDagGreet, dynamicDagShout, dynamicDagSkipped],
  });
  // !!

  // > Run the DAG
  const result = await rebuilt.run({ name: 'Hatchet' });

  const greeting = rebuilt.getTaskOutput(result, dynamicDagGreet);
  // !!

  console.log(greeting.message);
}

if (require.main === module) {
  main();
}
