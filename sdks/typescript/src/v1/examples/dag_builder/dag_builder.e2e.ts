import { makeE2EClient } from '../__e2e__/harness';
import { buildDag, leadRoutingDefinition, stepLibrary } from './builder';
import { notifySales, sendFollowUp, sendNurtureEmail, updateCrm } from './workflow';

function skippedSteps(result: Record<string, object>) {
  return Object.keys(result).filter((name) => 'skipped' in result[name]);
}

describe('dag-builder-e2e', () => {
  const hatchet = makeE2EClient();

  it('builds a DAG from a definition and takes a different branch for each lead', async () => {
    const created = await buildDag({ ...leadRoutingDefinition, id: crypto.randomUUID() }).create();
    const dag = hatchet.dynamicDags.fromJson(created.toJson(), {
      tasks: Object.values(stepLibrary),
    });

    const [bigLead, smallLead] = await Promise.all([
      dag.run({ email: 'ada@bigco.com' }),
      dag.run({ email: 'bob@smallco.com' }),
    ]);

    expect(skippedSteps(bigLead)).toEqual([sendNurtureEmail.name]);
    expect(dag.getTaskOutput(bigLead, updateCrm).lastMessage).toBe(
      'Do you have time for a call, ada@bigco.com?'
    );

    expect(skippedSteps(smallLead).sort()).toEqual([notifySales.name, sendFollowUp.name]);
    expect(dag.getTaskOutput(smallLead, updateCrm).lastMessage).toBe('Welcome, bob@smallco.com!');
  }, 60_000);
});
