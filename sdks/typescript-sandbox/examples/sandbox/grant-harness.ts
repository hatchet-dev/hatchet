import { HatchetClient } from '@hatchet-dev/typescript-sdk/v1';

// > Call Hatchet from inside the sandbox
const hatchet = HatchetClient.init();

export async function refund(orderId: string, amountCents: number) {
  return hatchet.run('tool-refund-order', { orderId, amountCents });
}

export async function startRefund(orderId: string, amountCents: number) {
  const ref = await hatchet.runNoWait('tool-refund-order', { orderId, amountCents });
  return hatchet.runs.getDetails(await ref.getWorkflowRunId());
}
// !!
