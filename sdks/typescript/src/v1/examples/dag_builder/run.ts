import { hatchet } from '../hatchet-client';
import { buildDag, leadRoutingDefinition, stepLibrary } from './builder';
import { updateCrm } from './workflow';

async function main() {
  // > Create the DAG when a customer saves
  const created = await buildDag(leadRoutingDefinition).create();
  const savedDag = created.toJson();
  // !!

  // > Run the saved DAG
  const dag = hatchet.dynamicDags.fromJson(savedDag, { tasks: Object.values(stepLibrary) });

  const result = await dag.run({ email: 'ada@bigco.com' });
  // !!

  console.log(dag.getTaskOutput(result, updateCrm).lastMessage);
}

if (require.main === module) {
  main();
}
