import { hatchet } from '../hatchet-client';
import { simple } from '../simple/workflow';

async function main() {
  // > Create an outbound webhook
  const workflowId = await hatchet.workflows.getWorkflowIdFromName(simple);

  await hatchet.webhooks.createOutbound({
    name: 'notify-on-finish',
    workflowId,
    destinationUrl: 'https://example.com/hatchet-webhooks',
    subscriptions: ['task-completed', 'task-failed'],
    signingSecret: process.env.HATCHET_OUTBOUND_WEBHOOK_SECRET!,
  });
  // !!
}

if (require.main === module) {
  main();
}
