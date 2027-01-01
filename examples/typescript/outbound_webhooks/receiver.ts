import { createHmac, timingSafeEqual } from 'crypto';
import type { OutboundWebhookPayload } from '@hatchet-dev/typescript-sdk/v1';

// > Verify the signature
export function isFromHatchet(
  rawBody: Buffer,
  signatureHeader: string,
  signingSecret: string
): boolean {
  const expected = Buffer.from(createHmac('sha256', signingSecret).update(rawBody).digest('hex'));
  const received = Buffer.from(signatureHeader);

  return expected.length === received.length && timingSafeEqual(expected, received);
}

// > Parse the payload
export function handleOutboundWebhook(rawBody: Buffer) {
  const payload: OutboundWebhookPayload = JSON.parse(rawBody.toString('utf8'));

  if (payload.event_type === 'task-failed') {
    console.log(payload.data.task_external_id, payload.data.reason);
  }
}
