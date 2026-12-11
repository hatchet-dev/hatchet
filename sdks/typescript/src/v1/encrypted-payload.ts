// Kept apart from `PayloadEncryptor`, which needs `node:crypto`, because `Context` and the
// declarations that import this module are part of the edge entry.
import type { z } from 'zod/v4';
import { NonRetryableError } from './task';
import type { PayloadEncryptor } from './encryption';

export const ENCRYPTED_PAYLOAD_KEY = '__hatchet_encrypted_payload';

/**
 * `wrapped_dek`, `nonce`, and `ct` are standard base64, which is how the proto JSON mapping writes bytes,
 * so that this can become a proto message without changing payloads that are already stored.
 */
export type EncryptedPayload = {
  v: 1;
  alg: 'AES-256-GCM';
  kid: string;
  wrapped_dek: string;
  nonce: string;
  ct: string;
};

export type EncryptedPayloadEnvelope = { __hatchet_encrypted_payload: EncryptedPayload };

/**
 * Thrown when a task receives an encrypted payload it may not decrypt, or when a client without a
 * `payload_encryptor` waits for the result of a run with encrypted payloads.
 */
export class PayloadDecryptionError extends NonRetryableError {
  constructor(message?: string) {
    super(message);
    this.name = 'PayloadDecryptionError';
  }
}

export function isEncryptedPayload(payload: unknown): payload is EncryptedPayloadEnvelope {
  return (
    typeof payload === 'object' &&
    payload !== null &&
    !Array.isArray(payload) &&
    ENCRYPTED_PAYLOAD_KEY in payload
  );
}

export function isEmptyPayload(payload: unknown): boolean {
  return (
    payload === undefined ||
    payload === null ||
    (typeof payload === 'object' && !Array.isArray(payload) && Object.keys(payload).length === 0)
  );
}

export async function decryptPayloadIfEncrypted(
  payload: unknown,
  payloadEncryptor: PayloadEncryptor | undefined
): Promise<unknown> {
  if (!isEncryptedPayload(payload)) {
    return payload;
  }

  if (!payloadEncryptor) {
    throw new PayloadDecryptionError(
      'Received an encrypted payload, but no `payload_encryptor` is set on the client config, ' +
        'or the task reading it belongs to a workflow that does not set `encryptPayloads: true`.'
    );
  }

  const plaintext = await payloadEncryptor.decrypt(payload[ENCRYPTED_PAYLOAD_KEY]);

  return JSON.parse(new TextDecoder().decode(plaintext));
}

export async function decryptRunOutput(
  output: unknown,
  payloadEncryptor: PayloadEncryptor | undefined
): Promise<unknown> {
  // The output of a standalone task's run is the task's output, and the output of a DAG's run is keyed by task name.
  const decryptedOutput = await decryptPayloadIfEncrypted(output, payloadEncryptor);

  if (
    typeof decryptedOutput !== 'object' ||
    decryptedOutput === null ||
    Array.isArray(decryptedOutput)
  ) {
    return decryptedOutput;
  }

  const decryptedOutputsByKey: Record<string, unknown> = {};
  for (const [key, value] of Object.entries(decryptedOutput)) {
    decryptedOutputsByKey[key] = await decryptPayloadIfEncrypted(value, payloadEncryptor);
  }

  return decryptedOutputsByKey;
}

export function validatePayload<T extends z.ZodTypeAny>(
  schema: T,
  payload: unknown,
  hideInputValuesInErrors: boolean
): z.infer<T> {
  if (!hideInputValuesInErrors) {
    return schema.parse(payload);
  }

  const result = schema.safeParse(payload);

  if (result.success) {
    return result.data;
  }

  // The worker sends the message and stack of a task's error to the engine in plain text, and a zod
  // error carries the decrypted payload in its messages (custom refinements) and its paths (record keys).
  // Only the issue codes are reported.
  const issueCodes = result.error.issues.map((issue) => issue.code).join(', ');

  throw new Error(
    `${result.error.issues.length} validation error(s): ${issueCodes}. ` +
      'Locations, messages, and values are omitted because the payload is encrypted.'
  );
}
