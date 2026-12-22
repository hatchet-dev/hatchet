import { randomUUID } from 'crypto';
import { startWorker, stopWorker } from '../__e2e__/harness';
import {
  ENCRYPTED_EVENT_KEY,
  durableParentOfEncryptedChild,
  encryptedChild,
  encryptedWorkflow,
  hatchet,
  waitForEncryptedEvent,
} from './worker';

const PLAINTEXT = 'anna karenina';

describe('encryption-e2e', () => {
  let worker: Awaited<ReturnType<typeof startWorker>> | undefined;

  beforeAll(async () => {
    worker = await startWorker({
      client: hatchet,
      name: 'encryption-e2e-worker',
      workflows: [
        encryptedWorkflow,
        encryptedChild,
        durableParentOfEncryptedChild,
        waitForEncryptedEvent,
      ],
    });
  });

  afterAll(async () => {
    await stopWorker(worker);
  });

  it('decrypts awaited results and keeps fetched payloads as ciphertext', async () => {
    const testRunId = randomUUID();
    const workflowInput = { name: 'Anna Karenina', role: 'protagonist' };
    const expectedOutput = { summary: 'ANNA KARENINA: PROTAGONIST' };

    // The worker decrypts the workflow input and the parent task's output to produce this.
    const ref = await encryptedWorkflow.runNoWait(workflowInput, {
      additionalMetadata: { test_run_id: testRunId },
    });

    expect((await ref.output).shout).toEqual(expectedOutput);

    // The durable task decrypts its child's result on the worker.
    expect((await durableParentOfEncryptedChild.run({})).summary).toBe('ANNA KARENINA: CHILD');

    // The durable task decrypts the payload of the event it waited for.
    const event = await hatchet.events.push(ENCRYPTED_EVENT_KEY, workflowInput, {
      scope: testRunId,
      encryptPayload: true,
    });

    expect((await waitForEncryptedEvent.run({ scope: testRunId })).summary).toBe(
      'Anna Karenina: protagonist'
    );

    const cron = await encryptedWorkflow.cron(
      `encryption-${testRunId}`,
      '0 0 1 1 *',
      workflowInput
    );
    const scheduledRun = await encryptedWorkflow.schedule(
      new Date(Date.now() + 24 * 60 * 60 * 1000),
      workflowInput
    );

    let payloadsByReadSite: Record<string, unknown>;
    try {
      const runId = await ref.getWorkflowRunId();
      const run = await hatchet.runs.get(runId);
      const { data: taskRun } = await hatchet.api.v1TaskGet(run.tasks[0].taskExternalId);
      const listedRuns = await hatchet.runs.list({
        additionalMetadata: { test_run_id: testRunId },
      });

      payloadsByReadSite = {
        'runs.get': [run.run.input, run.run.output, run.tasks.map((t) => [t.input, t.output])],
        v1TaskGet: [taskRun.input, taskRun.output],
        'runs.list': listedRuns.rows.map((listed) => [listed.input, listed.output]),
        'runs.getDetails': await hatchet.runs.getDetails(runId),
        'crons.get': (await hatchet.crons.get(cron)).input,
        'scheduled.get': (await hatchet.scheduled.get(scheduledRun)).input,
        'events.push': event.payload,
        v1EventGet: (await hatchet.api.v1EventGet(hatchet.tenantId, event.eventId)).data.payload,
        'events.list': (await hatchet.events.list({ eventIds: [event.eventId] })).rows?.map(
          (listed) => listed.payload
        ),
      };
    } finally {
      await hatchet.crons.delete(cron);
      await hatchet.scheduled.delete(scheduledRun);
    }

    expect(
      Object.entries(payloadsByReadSite)
        .filter(([, payloads]) => JSON.stringify(payloads).toLowerCase().includes(PLAINTEXT))
        .map(([readSite]) => readSite)
    ).toEqual([]);
  }, 180_000);
});
