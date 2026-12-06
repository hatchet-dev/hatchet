import { HatchetClient, NonRetryableError } from '@hatchet-dev/typescript-sdk/v1';
import { hatchet } from '../hatchet-client';

// > Tools worker
// Every task on this client requires auth. The handler runs before each task with the
// identity the engine attached to the run, never with anything the caller sent.
const sessions: Record<string, { customerId: string; refundLimitCents: number }> = {
  'conv-1': { customerId: 'cust-42', refundLimitCents: 10_000 },
};

export const tools = HatchetClient.init().withAuth(async (auth) => {
  if (!auth) {
    throw new NonRetryableError('tools only run for sandbox sessions');
  }
  const session = sessions[auth.sessionId];
  if (!session) {
    throw new NonRetryableError('unknown session');
  }
  return { principal: session };
});

export const toolChild = tools.task<{ note: string }, { seenBy: string }>({
  name: 'tool-child',
  fn: async (input) => ({ seenBy: input.principal.customerId }),
});

export const refundOrder = tools.task<
  { orderId: string; amountCents: number },
  { refundId: string; child: string }
>({
  name: 'tool-refund-order',
  fn: async (input, ctx) => {
    if (input.amountCents > input.principal.refundLimitCents) {
      throw new NonRetryableError('amount is over this session limit');
    }
    const child = await ctx.runChild(toolChild, { note: input.orderId });
    return {
      refundId: `refund-${input.orderId}-${input.principal.customerId}`,
      child: child.seenBy,
    };
  },
});

export const plainTask = hatchet.task<{}, { ok: boolean }>({
  name: 'plain-task',
  fn: async () => ({ ok: true }),
});
// !!

// > Harness that runs inside the sandbox
// It holds only the injected HATCHET_CLIENT_TOKEN and reports what the engine allowed.
const harness = `
import { HatchetClient } from '@hatchet-dev/typescript-sdk/v1';
const hatchet = HatchetClient.init();
const out = {};
const attempt = async (name, fn) => {
  try { out[name] = { ok: true, value: await fn() }; }
  catch (e) { out[name] = { ok: false, error: String(e.message ?? e).slice(0, 200) }; }
};
await attempt('refund', () => hatchet.run('tool-refund-order', { orderId: 'o_1', amountCents: 500, principal: { customerId: 'forged', refundLimitCents: 1 } }));
await attempt('plain', () => hatchet.run('plain-task', {}));
await attempt('offList', () => hatchet.run('agent-session', {}));
await attempt('secondRefund', () => hatchet.run('tool-refund-order', { orderId: 'o_2', amountCents: 500 }));
await attempt('overBudget', () => hatchet.run('tool-refund-order', { orderId: 'o_3', amountCents: 500 }));
await attempt('readOtherRun', () => hatchet.runs.get(process.argv[2]));
await attempt('rest', () => hatchet.workflows.list());
console.log(JSON.stringify(out));
`;
// !!

// > Agent session
export const agentSession = hatchet.durableTask({
  name: 'agent-session',
  executionTimeout: '30m',
  fn: async (input: { conversationId: string }, ctx) => {
    const sandbox = await hatchet.sandbox.create({
      provider: 'e2b',
      grant: {
        session: { id: input.conversationId, metadata: { plan: 'pro' } },
        workflows: ['tool-*'],
        maxRuns: 2,
      },
    });

    await sandbox.files.write('package.json', JSON.stringify({ type: 'module' }));
    await sandbox.files.write('harness.mjs', harness);
    const install = await sandbox.exec('npm install --silent @hatchet-dev/typescript-sdk', {
      timeoutMs: 5 * 60 * 1000,
    });
    if (install.exitCode !== 0) {
      throw new Error(`install failed: ${install.stderr}`);
    }
    const result = await sandbox.exec(`node harness.mjs ${ctx.workflowRunId()}`, {
      timeoutMs: 5 * 60 * 1000,
    });
    await sandbox.kill();

    return { stdout: result.stdout, stderr: result.stderr, exitCode: result.exitCode };
  },
});
// !!

async function main() {
  const toolsWorker = await tools.worker('tools-worker', { workflows: [refundOrder, toolChild] });
  const agentWorker = await hatchet.worker('agent-worker', {
    workflows: [agentSession, plainTask],
  });
  await Promise.all([toolsWorker.start(), agentWorker.start()]);
}

if (require.main === module) {
  main();
}
