// > Key provider
import { createCipheriv, createDecipheriv, randomBytes } from 'node:crypto';
import { z } from 'zod/v4';
import { DataKey, HatchetClient, KeyProvider, PayloadEncryptor } from '@hatchet-dev/typescript-sdk/v1';

// Hard-coded for the example only. In production, keep these keys in a KMS
// and call it from `generateDataKey` and `unwrapDataKey`.
//
// To rotate, add a key here and deploy that everywhere payloads are read, then
// change `CURRENT_KEY_ENCRYPTION_KEY_ID`. The old key stays in the mapping,
// because payloads encrypted before the rotation still need it.
const HARD_CODED_KEY_ENCRYPTION_KEYS_BY_ID: Record<string, Buffer> = {
  '2026-06': Buffer.from('000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f', 'hex'),
  '2026-12': Buffer.from('202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f', 'hex'),
};
const CURRENT_KEY_ENCRYPTION_KEY_ID = '2026-12';
const NONCE_LENGTH_BYTES = 12;
const AUTH_TAG_LENGTH_BYTES = 16;

class HardCodedKeyProvider implements KeyProvider {
  generateDataKey(): DataKey {
    const plaintext = randomBytes(32);
    const nonce = randomBytes(NONCE_LENGTH_BYTES);
    const cipher = createCipheriv(
      'aes-256-gcm',
      HARD_CODED_KEY_ENCRYPTION_KEYS_BY_ID[CURRENT_KEY_ENCRYPTION_KEY_ID],
      nonce
    );
    const wrapped = Buffer.concat([
      nonce,
      cipher.update(plaintext),
      cipher.final(),
      cipher.getAuthTag(),
    ]);

    return { keyId: CURRENT_KEY_ENCRYPTION_KEY_ID, plaintext, wrapped };
  }

  unwrapDataKey(keyId: string, wrapped: Uint8Array): Uint8Array {
    const nonce = wrapped.subarray(0, NONCE_LENGTH_BYTES);
    const ciphertext = wrapped.subarray(NONCE_LENGTH_BYTES, wrapped.length - AUTH_TAG_LENGTH_BYTES);
    const authTag = wrapped.subarray(wrapped.length - AUTH_TAG_LENGTH_BYTES);

    const decipher = createDecipheriv(
      'aes-256-gcm',
      HARD_CODED_KEY_ENCRYPTION_KEYS_BY_ID[keyId],
      nonce
    );
    decipher.setAuthTag(authTag);

    return Buffer.concat([decipher.update(ciphertext), decipher.final()]);
  }
}

// > Client
const payloadEncryptor = new PayloadEncryptor(new HardCodedKeyProvider());

export const hatchet = HatchetClient.init({ payload_encryptor: payloadEncryptor });

// > Encrypted workflow
export type EncryptedInput = {
  name: string;
  role: string;
};

type Summary = {
  summary: string;
};

type EncryptedWorkflowOutput = {
  shout: Summary;
};

export const encryptedWorkflow = hatchet.workflow<EncryptedInput, EncryptedWorkflowOutput>({
  name: 'encrypted-workflow',
  encryptPayloads: true,
});

const summarize = encryptedWorkflow.task({
  name: 'summarize',
  fn: (input): Summary => ({ summary: `${input.name}: ${input.role}` }),
});

export const shout = encryptedWorkflow.task({
  name: 'shout',
  parents: [summarize],
  fn: async (_, ctx): Promise<Summary> => ({
    summary: (await ctx.parentOutput(summarize)).summary.toUpperCase(),
  }),
});

export const encryptedChild = hatchet.task({
  name: 'encrypted-child',
  encryptPayloads: true,
  fn: (): Summary => ({ summary: 'anna karenina: child' }),
});

export const durableParentOfEncryptedChild = hatchet.durableTask({
  name: 'durable-parent-of-encrypted-child',
  encryptPayloads: true,
  fn: async (): Promise<Summary> => {
    const childOutput = await encryptedChild.run({});

    return { summary: childOutput.summary.toUpperCase() };
  },
});

export const ENCRYPTED_EVENT_KEY = 'encryption:summarize';

const encryptedInputSchema = z.object({
  name: z.string(),
  role: z.string(),
});

export const waitForEncryptedEvent = hatchet.durableTask({
  name: 'wait-for-encrypted-event',
  encryptPayloads: true,
  fn: async (input: { scope: string }, ctx): Promise<Summary> => {
    const event = await ctx.waitForEvent(
      ENCRYPTED_EVENT_KEY,
      undefined,
      encryptedInputSchema,
      input.scope,
      '1m'
    );

    return { summary: `${event.name}: ${event.role}` };
  },
});

async function main() {
  const worker = await hatchet.worker('encryption-worker', {
    workflows: [
      encryptedWorkflow,
      encryptedChild,
      durableParentOfEncryptedChild,
      waitForEncryptedEvent,
    ],
  });

  await worker.start();
}

if (require.main === module) {
  main();
}
