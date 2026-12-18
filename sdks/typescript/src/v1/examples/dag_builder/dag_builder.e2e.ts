import { makeE2EClient } from '../__e2e__/harness';
import { DagDefinition, acmeDefinition, buildDag, globexDefinition, stepLibrary } from './builder';
import type { LeadInput } from './workflow';

describe('dag-builder-e2e', () => {
  const hatchet = makeE2EClient();

  async function createAndRun(definition: DagDefinition, lead: LeadInput) {
    const created = await buildDag({ ...definition, customerId: crypto.randomUUID() }).create();
    const dag = hatchet.dynamicDags.fromJson(created.toJson(), {
      tasks: Object.values(stepLibrary),
    });

    return dag.run(lead);
  }

  it('routes the same lead differently for each customer', async () => {
    const lead = { email: 'ada@bigco.com' };

    const [acmeResult, globexResult] = await Promise.all([
      createAndRun(acmeDefinition, lead),
      createAndRun(globexDefinition, lead),
    ]);

    expect(acmeResult).toEqual({
      'look-up-company': { employees: 5000 },
      'notify-sales': { message: 'New lead: ada@bigco.com' },
      'send-welcome-email': { skipped: true },
      'update-crm': { email: 'ada@bigco.com' },
    });
    expect(globexResult).toEqual({
      'send-welcome-email': { message: 'Welcome, ada@bigco.com!' },
      'send-follow-up-email': { message: 'Any questions, ada@bigco.com?' },
      'check-crm': { previousDeals: 0 },
      'notify-sales': { skipped: true },
    });
  }, 60_000);
});
