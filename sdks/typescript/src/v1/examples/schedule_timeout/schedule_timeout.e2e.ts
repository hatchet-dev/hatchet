import { ConcurrencyLimitStrategy } from '@hatchet/v1';
import { V1TaskStatus } from '../../../clients/rest/generated/data-contracts';
import { makeE2EClient, makeTestScope, poll, startWorker, stopWorker } from '../__e2e__/harness';

const SCHEDULE_TIMEOUT_MESSAGE = 'Scheduling timed out';

// Run results reject with the failed tasks' error strings, so the rejection is serialized rather
// than read as an Error message.
async function rejectionOf(promise: Promise<unknown>): Promise<string> {
  const outcome = await promise.then(
    (value) => ({ rejected: false as const, value }),
    (reason: unknown) => ({ rejected: true as const, reason })
  );

  if (!outcome.rejected) {
    throw new Error(`expected rejection, resolved with ${JSON.stringify(outcome.value)}`);
  }

  return outcome.reason instanceof Error ? outcome.reason.message : JSON.stringify(outcome.reason);
}

// Registers the workflows with the engine, then stops the worker, so their runs stay queued until
// their schedule timeout fires.
async function registerWithoutWorker(
  hatchet: ReturnType<typeof makeE2EClient>,
  name: string,
  workflows: Parameters<typeof startWorker>[0]['workflows']
): Promise<void> {
  await stopWorker(await startWorker({ client: hatchet, name, workflows }));
}

describe('schedule-timeout-e2e', () => {
  const hatchet = makeE2EClient();
  const scope = makeTestScope('schedule_timeout');

  // Registered once by a worker that is stopped before any run is triggered, so every run
  // stays queued until its schedule timeout fires.
  const standaloneTask = hatchet.task({
    name: `${scope}_standalone`,
    scheduleTimeout: '2s',
    fn: async () => ({ ran: true }),
  });

  const dagWorkflow = hatchet.workflow({ name: `${scope}_dag` });
  const firstStep = dagWorkflow.task({
    name: 'first',
    scheduleTimeout: '2s',
    fn: async () => ({ ran: true }),
  });
  dagWorkflow.task({
    name: 'second',
    parents: [firstStep],
    fn: async () => ({ ran: true }),
  });

  beforeAll(async () => {
    await registerWithoutWorker(hatchet, `${scope}_registrar`, [standaloneTask, dagWorkflow]);
  }, 60_000);

  it('run() rejects with the schedule timeout reason', async () => {
    const message = await rejectionOf(standaloneTask.run({}));

    expect(message).toContain(SCHEDULE_TIMEOUT_MESSAGE);
  }, 60_000);

  it('runNoWait().output rejects with the schedule timeout reason', async () => {
    const ref = await standaloneTask.runNoWait({});

    const message = await rejectionOf(ref.output);

    expect(message).toContain(SCHEDULE_TIMEOUT_MESSAGE);
  }, 60_000);

  it('records the run as failed with the schedule timeout reason', async () => {
    const ref = await standaloneTask.runNoWait({});
    await rejectionOf(ref.output);

    const run = await poll(() => hatchet.runs.get(ref), {
      timeoutMs: 30_000,
      intervalMs: 200,
      label: 'schedule timeout run terminal status',
      shouldStop: (r) =>
        ![V1TaskStatus.QUEUED, V1TaskStatus.RUNNING].includes(r.run.status as V1TaskStatus),
    });

    expect(run.run.status).toBe(V1TaskStatus.FAILED);
    expect(run.tasks[0].status).toBe(V1TaskStatus.FAILED);
    expect(run.tasks[0].errorMessage).toContain(SCHEDULE_TIMEOUT_MESSAGE);
  }, 60_000);

  it('a DAG workflow run rejects when its first step times out waiting to be scheduled', async () => {
    const message = await rejectionOf(dagWorkflow.run({}));

    expect(message).toContain(SCHEDULE_TIMEOUT_MESSAGE);
  }, 60_000);
});

describe('schedule-timeout-e2e (concurrency queue)', () => {
  const hatchet = makeE2EClient();
  const scope = makeTestScope('schedule_timeout_concurrency');

  // One slot per group and no worker: the first run takes the slot and waits in the task queue,
  // while the second waits in the concurrency queue. Both time out before being scheduled.
  const singleSlotTask = hatchet.task({
    name: `${scope}_single_slot`,
    scheduleTimeout: '3s',
    concurrency: {
      maxRuns: 1,
      limitStrategy: ConcurrencyLimitStrategy.GROUP_ROUND_ROBIN,
      expression: "'single-group'",
    },
    fn: async () => ({ ran: true }),
  });

  beforeAll(async () => {
    await registerWithoutWorker(hatchet, `${scope}_registrar`, [singleSlotTask]);
  }, 60_000);

  it('runs waiting on a concurrency slot reject with the schedule timeout reason', async () => {
    const messages = await Promise.all([
      rejectionOf(singleSlotTask.run({})),
      rejectionOf(singleSlotTask.run({})),
    ]);

    for (const message of messages) {
      expect(message).toContain(SCHEDULE_TIMEOUT_MESSAGE);
    }
  }, 60_000);
});

describe('schedule-timeout-e2e (other cancellations)', () => {
  const hatchet = makeE2EClient();
  const scope = makeTestScope('schedule_timeout_other_cancel');

  // No worker and a long schedule timeout: the first run holds the only slot, so the second is
  // cancelled by the concurrency strategy long before any schedule timeout could fire.
  const cancelNewestTask = hatchet.task({
    name: `${scope}_cancel_newest`,
    scheduleTimeout: '60s',
    concurrency: {
      maxRuns: 1,
      limitStrategy: ConcurrencyLimitStrategy.CANCEL_NEWEST,
      expression: "'single-group'",
    },
    fn: async () => ({ ran: true }),
  });

  beforeAll(async () => {
    await registerWithoutWorker(hatchet, `${scope}_registrar`, [cancelNewestTask]);
  }, 60_000);

  it('a concurrency cancellation does not report a schedule timeout error', async () => {
    const refs = [await cancelNewestTask.runNoWait({}), await cancelNewestTask.runNoWait({})];
    const runIds = await Promise.all(refs.map((ref) => ref.getWorkflowRunId()));

    try {
      // Whichever run loses the slot is cancelled by the strategy; the other stays queued.
      const cancelledIndex = await poll(
        async () => {
          const runs = await Promise.all(
            runIds.map((id) => hatchet.runs.get(id).catch(() => undefined))
          );
          return runs.findIndex((r) => r?.run.status === V1TaskStatus.CANCELLED);
        },
        {
          timeoutMs: 30_000,
          intervalMs: 200,
          label: 'concurrency cancellation',
          shouldStop: (index) => index !== -1,
        }
      );

      // An intentional cancel is reported with an empty error, which run listeners resolve.
      await expect(refs[cancelledIndex].output).resolves.toBeDefined();

      const run = await hatchet.runs.get(runIds[cancelledIndex]);
      expect(run.tasks[0].errorMessage ?? '').not.toContain(SCHEDULE_TIMEOUT_MESSAGE);
    } finally {
      await hatchet.runs.cancel({ ids: runIds });
    }
  }, 60_000);
});

describe('schedule-timeout-e2e (spawned children and later steps)', () => {
  const hatchet = makeE2EClient();
  const scope = makeTestScope('schedule_timeout_children');

  // Registered by a worker that is stopped before any run, so every child run times out.
  const unservedChild = hatchet.task({
    name: `${scope}_child`,
    scheduleTimeout: '2s',
    fn: async () => ({ ran: true }),
  });

  const durableParent = hatchet.durableTask({
    name: `${scope}_durable_parent`,
    executionTimeout: '30s',
    fn: async () => ({ child: await unservedChild.run({}) }),
  });

  const plainParent = hatchet.task({
    name: `${scope}_plain_parent`,
    executionTimeout: '30s',
    fn: async () => ({ child: await unservedChild.run({}) }),
  });

  // The first step runs on the live worker; the second requires a label no worker has, so it
  // times out waiting to be scheduled after the first step completes.
  const labelledDag = hatchet.workflow({ name: `${scope}_labelled_dag` });
  const servedStep = labelledDag.task({
    name: 'served',
    fn: async () => ({ ran: true }),
  });
  labelledDag.task({
    name: 'unassignable',
    parents: [servedStep],
    scheduleTimeout: '3s',
    desiredWorkerLabels: {
      [`${scope}_missing`]: { value: 'never', required: true },
    },
    fn: async () => ({ ran: true }),
  });

  let worker: Awaited<ReturnType<typeof startWorker>> | undefined;

  beforeAll(async () => {
    await registerWithoutWorker(hatchet, `${scope}_registrar`, [unservedChild]);

    worker = await startWorker({
      client: hatchet,
      name: `${scope}_worker`,
      workflows: [durableParent, plainParent, labelledDag],
    });
  }, 60_000);

  afterAll(async () => {
    await stopWorker(worker);
  });

  it('a durable parent fails with the schedule timeout reason of its child', async () => {
    const message = await rejectionOf(durableParent.run({}));

    expect(message).toContain(SCHEDULE_TIMEOUT_MESSAGE);
  }, 60_000);

  // Known SDK gap: a child run rejects with an array of error strings, and the worker reports a
  // thrown non-Error as "{}", so the parent loses the child's reason. Remove `.failing` once the
  // worker serializes non-Error rejections.
  it.failing(
    'a task parent fails with the schedule timeout reason of its child',
    async () => {
      const message = await rejectionOf(plainParent.run({}));

      expect(message).toContain(SCHEDULE_TIMEOUT_MESSAGE);
    },
    60_000
  );

  it('a DAG run rejects when a later step cannot be assigned before its schedule timeout', async () => {
    const ref = await labelledDag.runNoWait({});

    const message = await rejectionOf(ref.output);
    expect(message).toContain(SCHEDULE_TIMEOUT_MESSAGE);

    const run = await hatchet.runs.get(ref);
    const step = (name: string) => run.tasks.find((t) => t.actionId?.endsWith(`:${name}`));
    expect(step('served')?.status).toBe(V1TaskStatus.COMPLETED);
    expect(step('unassignable')?.status).toBe(V1TaskStatus.FAILED);
    expect(step('unassignable')?.errorMessage).toContain(SCHEDULE_TIMEOUT_MESSAGE);
  }, 60_000);
});

describe('schedule-timeout-e2e (batched task)', () => {
  const hatchet = makeE2EClient();
  const scope = makeTestScope('schedule_timeout_batch');

  const unservedBatch = hatchet.batchTask({
    name: `${scope}_batch`,
    scheduleTimeout: '2s',
    batch: { maxSize: 10, maxInterval: 500 },
    fn: async (tasks: Record<string, Record<string, never>>) =>
      Object.fromEntries(Object.keys(tasks).map((id) => [id, { ran: true }])),
  });

  beforeAll(async () => {
    await registerWithoutWorker(hatchet, `${scope}_registrar`, [unservedBatch]);
  }, 60_000);

  it('batched runs reject with the schedule timeout reason', async () => {
    const messages = await Promise.all([
      rejectionOf(unservedBatch.run({})),
      rejectionOf(unservedBatch.run({})),
    ]);

    for (const message of messages) {
      expect(message).toContain(SCHEDULE_TIMEOUT_MESSAGE);
    }
  }, 60_000);
});

describe('schedule-timeout-e2e (API cancel)', () => {
  const hatchet = makeE2EClient();
  const scope = makeTestScope('schedule_timeout_api_cancel');

  // No worker and a long schedule timeout, so the run is still queued when it's cancelled.
  const queuedTask = hatchet.task({
    name: `${scope}_queued`,
    scheduleTimeout: '60s',
    fn: async () => ({ ran: true }),
  });

  beforeAll(async () => {
    await registerWithoutWorker(hatchet, `${scope}_registrar`, [queuedTask]);
  }, 60_000);

  it('a run cancelled through the API resolves with no error', async () => {
    const ref = await queuedTask.runNoWait({});
    const runId = await ref.getWorkflowRunId();

    await poll(() => hatchet.runs.get(runId), {
      timeoutMs: 30_000,
      intervalMs: 200,
      label: 'run queued',
      shouldStop: (r) => r.run.status === V1TaskStatus.QUEUED,
    });

    await hatchet.runs.cancel({ ids: [runId] });

    // An intentional cancel is reported with an empty error, which run listeners resolve.
    await expect(ref.output).resolves.toBeDefined();

    const run = await poll(() => hatchet.runs.get(runId), {
      timeoutMs: 30_000,
      intervalMs: 200,
      label: 'run cancelled',
      shouldStop: (r) => r.run.status === V1TaskStatus.CANCELLED,
    });
    expect(run.tasks[0].status).toBe(V1TaskStatus.CANCELLED);
    expect(run.tasks[0].errorMessage ?? '').toBe('');
  }, 60_000);
});

describe('schedule-timeout-e2e (on-failure step)', () => {
  const hatchet = makeE2EClient();
  const scope = makeTestScope('schedule_timeout_on_failure');

  // The step requires a label no worker has, so it times out while the live worker can still
  // run the on-failure step.
  const workflowWithOnFailure = hatchet.workflow({ name: `${scope}_workflow` });
  workflowWithOnFailure.task({
    name: 'unassignable',
    scheduleTimeout: '2s',
    desiredWorkerLabels: {
      [`${scope}_missing`]: { value: 'never', required: true },
    },
    fn: async () => ({ ran: true }),
  });
  workflowWithOnFailure.onFailure({
    name: 'on_failure',
    fn: async (_input, ctx) => ({ errors: ctx.errors() }),
  });

  let worker: Awaited<ReturnType<typeof startWorker>> | undefined;

  beforeAll(async () => {
    worker = await startWorker({
      client: hatchet,
      name: `${scope}_worker`,
      workflows: [workflowWithOnFailure],
    });
  }, 60_000);

  afterAll(async () => {
    await stopWorker(worker);
  });

  // A step that times out waiting to be scheduled counts as cancelled within the DAG, so the run is
  // cancelled and the on-failure handler does not run.
  it('a schedule timeout cancels the DAG run without running the on-failure handler', async () => {
    const ref = await workflowWithOnFailure.runNoWait({});

    const message = await rejectionOf(ref.output);
    expect(message).toContain(SCHEDULE_TIMEOUT_MESSAGE);

    const run = await poll(() => hatchet.runs.get(ref), {
      timeoutMs: 30_000,
      intervalMs: 200,
      label: 'run finalized',
      shouldStop: (r) =>
        ![V1TaskStatus.QUEUED, V1TaskStatus.RUNNING].includes(r.run.status as V1TaskStatus),
    });

    expect(run.run.status).toBe(V1TaskStatus.CANCELLED);

    const step = (name: string) => run.tasks.find((t) => t.actionId?.endsWith(`:${name}`));
    expect(step('unassignable')?.status).toBe(V1TaskStatus.FAILED);
    expect(step('unassignable')?.errorMessage).toContain(SCHEDULE_TIMEOUT_MESSAGE);

    // the handler returns its errors, so any output carrying them means it ran
    expect(JSON.stringify(step('on-failure-task')?.output ?? {})).not.toContain('errors');
  }, 60_000);
});
