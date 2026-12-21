import { hatchet } from '../hatchet-client';
import { acmeDefinition, buildDag, globexDefinition, stepLibrary } from './builder';
import type { LeadInput } from './workflow';

async function main() {
  // > Create a DAG when a customer saves
  const savedDags: Record<string, string> = {};

  for (const definition of [acmeDefinition, globexDefinition]) {
    const created = await buildDag(definition).create();
    savedDags[definition.customerId] = created.toJson();
  }
  // !!

  // > Run a customer's DAG
  const routeLead = (customerId: string, lead: LeadInput) => {
    const dag = hatchet.dynamicDags.fromJson(savedDags[customerId], {
      tasks: Object.values(stepLibrary),
    });

    return dag.run(lead);
  };

  const lead = { email: 'ada@bigco.com' };

  console.log(await routeLead('acme', lead));
  console.log(await routeLead('globex', lead));
  // !!
}

if (require.main === module) {
  main();
}
