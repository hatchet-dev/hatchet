import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { setTimeout as sleep } from 'node:timers/promises';
import { after, test } from 'node:test';
import { HatchetClient, NonRetryableError } from '@hatchet-dev/typescript-sdk/v1';
import { ZodError } from 'zod';
import '../dist/index.js';

// Runs against a live Hatchet with the sandbox operator enabled and one provider configured.
// The sandbox only has to exist and hold the injected token, every call is made from here with
// that token, so the engine does not need to be reachable from the provider's network.
const provider = process.env.SANDBOX_PROVIDER;
const template = process.env.SANDBOX_TEMPLATE;
const live = Boolean(process.env.HATCHET_CLIENT_TOKEN && provider);
const opts = {
  skip: live ? false : 'set HATCHET_CLIENT_TOKEN and SANDBOX_PROVIDER',
  timeout: 40 * 60_000,
};

const suite = `grant-${randomUUID().slice(0, 8)}`;
const tags = { suite: 'grant-e2e', session: suite };
const log = (...parts) => console.log('   ', ...parts);

const sessions = {
  'conv-1': { customerId: 'cust-42', refundLimitCents: 10_000 },
};

const hatchet = live ? HatchetClient.init() : undefined;
const tools = live
  ? HatchetClient.init().withAuth(async (auth) => {
      if (!auth) {
        throw new NonRetryableError('tools only run for sandbox sessions');
      }
      const session = sessions[auth.sessionId];
      if (!session) {
        throw new NonRetryableError('unknown session');
      }
      return { principal: session, sessionMetadata: auth.sessionMetadata ?? {} };
    })
  : undefined;

const toolChild = tools?.task({
  name: 'tool-child',
  fn: async (input) => ({ seenBy: input.principal.customerId }),
});
const plainChild = hatchet?.task({ name: 'plain-child', fn: async () => ({ ok: true }) });
const plainTask = hatchet?.task({ name: 'plain-task', fn: async () => ({ ok: true }) });
const plainDag = hatchet?.workflow({ name: 'plain-dag' });
const dagFirst = plainDag?.task({ name: 'first', fn: async () => ({ ok: true }) });
plainDag?.task({ name: 'second', parents: [dagFirst], fn: async () => ({ ok: true }) });
const refundOrder = tools?.task({
  name: 'tool-refund-order',
  fn: async (input, ctx) => {
    if (input.amountCents > input.principal.refundLimitCents) {
      throw new NonRetryableError('amount is over this session limit');
    }
    const child = await ctx.runChild(toolChild, { note: input.orderId });
    const plain = await ctx.runChild(plainChild, {});
    return {
      refundId: `refund-${input.orderId}-${input.principal.customerId}`,
      child: child.seenBy,
      plainChild: plain.ok,
      sessionMetadata: input.sessionMetadata,
    };
  },
});

// Creates the sandbox with a grant, leaves the injected token on disk for the test to pick up,
// then stays alive for holdMs so the test can act while the owning run is still active. The hold
// must not touch the sandbox, the operator serialises turns per sandbox and the test needs its own.
const agentSession = hatchet?.durableTask({
  name: 'grant-agent-session',
  executionTimeout: '30m',
  retries: 1,
  fn: async (input, ctx) => {
    const sandbox = await hatchet.sandbox.create({
      provider,
      template,
      metadata: { suite: 'grant-e2e', session: input.suite, role: input.role },
      grant: {
        session: { id: input.sessionId, metadata: { plan: 'pro' } },
        workflows: input.workflows,
        maxRuns: input.maxRuns,
      },
    });
    const dump = await sandbox.exec('printenv HATCHET_CLIENT_TOKEN > token.txt');
    if (dump.exitCode !== 0) {
      throw new Error(`the sandbox has no HATCHET_CLIENT_TOKEN: ${dump.stderr}`);
    }
    if (input.failFirst && ctx.retryCount() === 0) {
      throw new Error('the first attempt fails on purpose');
    }
    if (input.holdMs) {
      await sleep(input.holdMs);
    }
    return { sandboxId: sandbox.sandboxId };
  },
});

after(async () => {
  if (!live) return;
  log('cleanup deleted', await hatchet.sandbox.delete({ metadata: { suite: tags.suite } }));
});

async function registered(name) {
  for (let i = 0; i < 60; i++) {
    const { rows = [] } = await hatchet.workflows.list({ name, limit: 100 });
    if (rows.some((r) => r.name === name)) return;
    await sleep(1000);
  }
  throw new Error(`workflow ${name} was not registered in time`);
}

// Starts an agent session and returns a client that holds the token minted into its sandbox.
async function sandboxClient(role, grant, holdMs) {
  const ref = await hatchet.runNoWait(agentSession, { suite, role, holdMs, ...grant });
  const ownRunId = await ref.getWorkflowRunId();
  let info;
  for (let i = 0; i < 600 && !info; i++) {
    [info] = await hatchet.sandbox.list({ metadata: { ...tags, role } });
    if (!info) await sleep(1000);
  }
  assert.ok(info, `no sandbox with role ${role} appeared`);
  const sandbox = await hatchet.sandbox.connect(info.sandboxId);
  for (let i = 0; i < 300 && !(await sandbox.files.exists('token.txt')); i++) {
    await sleep(1000);
  }
  const token = (await sandbox.files.read('token.txt')).trim();
  assert.ok(token, 'the sandbox received HATCHET_CLIENT_TOKEN');
  return { ref, ownRunId, info, sandbox, client: HatchetClient.init({ token }) };
}

async function untilRun(id, ready) {
  for (let i = 0; i < 180; i++) {
    const details = await hatchet.runs.get(id);
    if (ready(details)) return details;
    await sleep(1000);
  }
  throw new Error(`run ${id} did not reach the expected state`);
}

const forged = { customerId: 'forged', refundLimitCents: 1 };
const refund = (client, orderId, amountCents = 500) =>
  client
    .run('tool-refund-order', { orderId, amountCents, principal: forged })
    .then((out) => unwrap(out, 'tool-refund-order'));
// A denied trigger rejects with an Error, a failed run rejects with the task's error strings, and a
// run triggered by name resolves to its outputs keyed by task name.
const messageOf = (e) =>
  e instanceof Error ? e.message : Array.isArray(e) ? e.join('\n') : String(e);
const failure = (promise) =>
  promise.then(
    () => assert.fail('expected a rejection'),
    (e) => messageOf(e)
  );
const unwrap = (out, name) => (out && typeof out === 'object' && name in out ? out[name] : out);

test('grant: a sandbox calls Hatchet as its session and nothing more', opts, async (t) => {
  const toolsWorker = await tools.worker(`${suite}-tools`, { workflows: [refundOrder, toolChild] });
  const agentWorker = await hatchet.worker(`${suite}-agent`, {
    workflows: [agentSession, plainTask, plainChild, plainDag],
  });
  toolsWorker.start();
  agentWorker.start();
  t.after(() => Promise.allSettled([toolsWorker.stop(), agentWorker.stop()]));
  for (const name of [
    'tool-refund-order',
    'tool-child',
    'plain-task',
    'plain-child',
    'plain-dag',
    'grant-agent-session',
  ]) {
    await registered(name);
  }

  await t.test('every engine check, then the end of the run, then kill', async () => {
    const { ref, ownRunId, sandbox, client } = await sandboxClient(
      'full',
      { sessionId: 'conv-1', workflows: ['tool-*', 'plain-*'], maxRuns: 2 },
      240_000
    );

    const ok = await client.runNoWait('tool-refund-order', {
      orderId: 'o_1',
      amountCents: 500,
      principal: forged,
    });
    const okRunId = await ok.getWorkflowRunId();
    const out = unwrap(await ok.output, 'tool-refund-order');
    log('refund', out);
    assert.equal(out.refundId, 'refund-o_1-cust-42', 'handler principal replaced the forged one');
    assert.equal(out.child, 'cust-42', 'withAuth child inherits the session');
    assert.equal(out.plainChild, true, 'a plain child of a tool runs without a handler');
    assert.deepEqual(out.sessionMetadata, { plan: 'pro' });

    assert.match(
      await failure(client.run('plain-task', {})),
      /requires_auth/,
      'granted by list but not registered with withAuth'
    );
    assert.match(await failure(client.run('grant-agent-session', {})), /not granted/);
    assert.match(
      await failure(refund(client, 'o_2', 999_999)),
      /over this session limit/,
      'the task body still enforces its own rule'
    );
    assert.match(
      await failure(refund(client, 'o_3')),
      /used all 2 runs/,
      'refused calls did not consume the budget, the two accepted ones did'
    );
    assert.ok(await client.runs.getDetails(okRunId), 'a run the token triggered is readable');
    assert.match(
      await failure(client.runs.get(okRunId)),
      /40[13]|unauthori[sz]ed|forbidden/i,
      'runs.get goes over REST, a run token has none'
    );
    assert.match(await failure(client.runs.getDetails(ownRunId)), /did not trigger/);
    const dagRef = await hatchet.runNoWait(plainDag, {});
    const dagRunId = await dagRef.getWorkflowRunId();
    await dagRef.output;
    assert.match(
      await failure(client.runs.getDetails(dagRunId)),
      /did not trigger/,
      'a DAG run of the tenant is not readable either'
    );
    assert.ok(await hatchet.runRef(dagRunId).output, 'the tenant token reads the finished DAG');
    assert.equal(
      await Promise.race([client.runRef(dagRunId).output, sleep(10_000).then(() => 'nothing')]),
      'nothing',
      'subscribing to a DAG run the token did not trigger yields nothing'
    );
    assert.match(
      await failure(client.workflows.list()),
      /40[13]|unauthori[sz]ed|forbidden/i,
      'no REST for a run token'
    );
    assert.match(
      await failure(client.events.push('grant-e2e:probe', {})),
      /capability/,
      'no gRPC outside the run-token capability'
    );
    assert.match(
      await failure(
        client.admin.runWorkflow(
          'tool-refund-order',
          { orderId: 'o_child', amountCents: 1 },
          {
            parentId: ownRunId,
            parentTaskRunExternalId: ownRunId,
          }
        )
      ),
      /child/,
      'a sandbox cannot pretend to spawn a child of another run'
    );

    await ref.output;
    assert.match(await failure(refund(client, 'o_after')), /has ended/, 'the owning run ended');

    await sandbox.kill();
    assert.match(
      await failure(refund(client, 'o_killed')),
      /invalid auth token|unauthenticated/i,
      'kill revoked the token'
    );
  });

  await t.test('a retried agent session keeps its sandbox and its token', async () => {
    const { ref, ownRunId, sandbox, client } = await sandboxClient(
      'retry',
      { sessionId: 'conv-1', workflows: ['tool-*'], failFirst: true },
      60_000
    );
    await untilRun(
      ownRunId,
      (d) => d.run.status === 'RUNNING' && d.tasks.some((task) => (task.retryCount ?? 0) >= 1)
    );
    const rows = await hatchet.sandbox.list({ metadata: { ...tags, role: 'retry' } });
    assert.equal(
      rows.length,
      1,
      'the retry replayed sandbox.create instead of making another sandbox'
    );
    const out = await refund(client, 'o_retry');
    assert.equal(
      out.refundId,
      'refund-o_retry-cust-42',
      'the token minted before the failure still works after the retry'
    );
    await ref.output;
    await sandbox.kill();
  });

  await t.test('a replayed agent session brings its sandbox token back', async () => {
    const { ref, ownRunId, sandbox, client } = await sandboxClient(
      'replay',
      { sessionId: 'conv-1', workflows: ['tool-*'] },
      45_000
    );
    await ref.output;
    assert.match(await failure(refund(client, 'o_ended')), /has ended/);
    await hatchet.runs.replay({ ids: [ownRunId] });
    await untilRun(ownRunId, (d) => d.run.status === 'RUNNING');
    const out = await refund(client, 'o_replayed');
    assert.equal(
      out.refundId,
      'refund-o_replayed-cust-42',
      'the same token works again while the replayed run is alive'
    );
    const rows = await hatchet.sandbox.list({ metadata: { ...tags, role: 'replay' } });
    assert.equal(rows.length, 1, 'the replay reconnected to the same sandbox');
    await hatchet.runRef(ownRunId).output;
    await sandbox.kill();
    assert.match(
      await failure(refund(client, 'o_killed_after_replay')),
      /invalid auth token|unauthenticated/i,
      'kill still ends it for good'
    );
  });

  await t.test('a grant needs a calling task run', async () => {
    await assert.rejects(
      hatchet.sandbox.create({
        provider,
        template,
        metadata: { ...tags, role: 'outside' },
        grant: { session: { id: 'conv-1' }, workflows: ['tool-*'] },
      }),
      /inside a task run/
    );
  });

  await t.test('a grant is validated before it leaves the client', async () => {
    await assert.rejects(
      hatchet.sandbox.create({ provider, grant: { session: { id: 'conv-1' }, workflows: [] } }),
      (e) => e instanceof ZodError
    );
  });

  await t.test('a withAuth workflow refuses runs that carry no session', async () => {
    await assert.rejects(
      hatchet.run('tool-refund-order', { orderId: 'o_direct', amountCents: 1 }),
      /tools only run for sandbox sessions/
    );
  });

  await t.test('the handler refuses a session it does not know', async () => {
    const { ref, sandbox, client } = await sandboxClient(
      'unknown',
      { sessionId: 'nobody', workflows: ['tool-*'] },
      90_000
    );
    assert.match(await failure(refund(client, 'o_nobody')), /unknown session/);
    await ref.output;
    await sandbox.kill();
  });
});
