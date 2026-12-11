import { createCipheriv, createDecipheriv, randomBytes } from 'node:crypto';
import { DEFAULT_LOGGER } from '@clients/hatchet-client/hatchet-logger';
import { EncryptedPayload, EncryptedPayloadEnvelope } from './encrypted-payload';

const AES_GCM_NONCE_LENGTH_BYTES = 12;
const AES_GCM_AUTH_TAG_LENGTH_BYTES = 16;
const MAX_CACHED_UNWRAPPED_DATA_KEYS = 1000;
const DEFAULT_DATA_KEY_REFRESH_INTERVAL_MS = 60 * 60 * 1000;

export type DataKey = {
  keyId: string;
  plaintext: Uint8Array;
  wrapped: Uint8Array;
};

/**
 * Wraps and unwraps data keys with a key the customer controls (e.g. a KMS key).
 * The SDK awaits both methods before it sends or reads a payload, so give the KMS client a short timeout.
 *
 * Rotating the wrapping key: every encrypted payload stores the `keyId` of the wrapping key its data key was wrapped with,
 * and Hatchet never re-encrypts a stored payload. To rotate, return the new wrapping key's id from `generateDataKey`
 * and keep unwrapping with whichever key `unwrapDataKey` is asked for.
 *
 * - Deploy the ability to unwrap with the new key to every process that reads payloads (workers and clients that
 *   wait for run results) before any process starts wrapping with it.
 * - Keep an old wrapping key usable for as long as Hatchet retains payloads encrypted under it.
 *   A payload whose wrapping key is deleted can never be decrypted.
 * - A process keeps the data keys it has already unwrapped in memory, so disabling a wrapping key
 *   only stops a running process from decrypting data keys it has not seen yet.
 */
export interface KeyProvider {
  /**
   * Generate a new 256-bit data key and wrap it with the current wrapping key.
   * @returns The data key, with the id of the wrapping key as its `keyId`.
   */
  generateDataKey(): DataKey | Promise<DataKey>;

  /**
   * Unwrap a data key with the wrapping key it was wrapped with, which is not necessarily the current one.
   * @param keyId - The `keyId` that `generateDataKey` returned when this data key was generated.
   * @param wrapped - The wrapped data key.
   * @returns The plaintext data key.
   */
  unwrapDataKey(keyId: string, wrapped: Uint8Array): Uint8Array | Promise<Uint8Array>;
}

export type PayloadEncryptorOptions = {
  /** How long to use a data key for encryption before generating a new one. Defaults to one hour. */
  dataKeyRefreshIntervalMs?: number;
};

/**
 * Encrypts task inputs and outputs with AES-256-GCM before they leave the process, so the Hatchet engine only stores ciphertext.
 *
 * Each process generates one data key from the `KeyProvider` and reuses it for encryption. The first encryption
 * after the key is `dataKeyRefreshIntervalMs` old generates a new one. If the key provider fails then, the process
 * logs the error and keeps the key it has for another `dataKeyRefreshIntervalMs`. It only throws when it has no key yet.
 *
 * Only the inputs of runs triggered through a workflow or task object declared with `encryptPayloads: true` and their task outputs
 * are encrypted. Inputs sent any other way (`hatchet.run` with a workflow name, `runs.create`, `crons.create`,
 * `scheduled.create`, events, the dashboard) are sent in plain text, and the worker runs them with a warning.
 * Logs, streams, additional metadata, event and filter payloads, and the messages and stacks of errors thrown
 * by your tasks are also sent in plain text.
 *
 * Set `payload_encryptor` on every worker and client that reads payloads before any workflow sets `encryptPayloads: true`,
 * because a process without one fails every encrypted payload it receives.
 * Payloads are only decrypted where a task reads them and where a client waits for a run's result (e.g. `run`, `ref.output`).
 * Everything else that fetches runs, events, crons, or scheduled runs (e.g. `runs.get`, `runs.list`, `events.list`)
 * returns the encrypted form as stored.
 * A worker only decrypts inputs, parent outputs, and event payloads in tasks of workflows that set `encryptPayloads: true`,
 * so that the engine cannot get a decrypted value back in a plain text output by sending a ciphertext to another workflow.
 * A task of any other workflow fails if one of those is encrypted. Any task can read the result of a child it spawned.
 *
 * Decrypting costs one key provider call per data key the process has not seen before
 * (i.e. roughly one per producing process per `dataKeyRefreshIntervalMs`).
 */
export class PayloadEncryptor {
  private readonly keyProvider: KeyProvider;
  private readonly dataKeyRefreshIntervalMs: number;
  private readonly logger = DEFAULT_LOGGER('PayloadEncryptor');

  private currentDataKey: Promise<DataKey> | undefined;
  private currentDataKeyCreatedAtMs = 0;

  private readonly unwrappedDataKeysByWrappedDataKey = new Map<string, Promise<Uint8Array>>();

  /**
   * @param keyProvider - The provider that generates and unwraps data keys, e.g. with the customer's KMS.
   * @param options - How long to use a data key before generating a new one.
   */
  constructor(keyProvider: KeyProvider, options: PayloadEncryptorOptions = {}) {
    this.keyProvider = keyProvider;
    this.dataKeyRefreshIntervalMs =
      options.dataKeyRefreshIntervalMs ?? DEFAULT_DATA_KEY_REFRESH_INTERVAL_MS;
  }

  async encrypt(serializedPayload: string | Uint8Array): Promise<EncryptedPayloadEnvelope> {
    const dataKey = await this.getCurrentDataKey();
    const nonce = randomBytes(AES_GCM_NONCE_LENGTH_BYTES);

    const cipher = createCipheriv('aes-256-gcm', dataKey.plaintext, nonce);
    const ciphertextWithAuthTag = Buffer.concat([
      cipher.update(serializedPayload),
      cipher.final(),
      cipher.getAuthTag(),
    ]);

    return {
      __hatchet_encrypted_payload: {
        v: 1,
        alg: 'AES-256-GCM',
        kid: dataKey.keyId,
        wrapped_dek: Buffer.from(dataKey.wrapped).toString('base64'),
        nonce: nonce.toString('base64'),
        ct: ciphertextWithAuthTag.toString('base64'),
      },
    };
  }

  async decrypt(encryptedPayload: EncryptedPayload): Promise<Uint8Array> {
    if (encryptedPayload.v !== 1 || encryptedPayload.alg !== 'AES-256-GCM') {
      throw new Error(
        `Unsupported encrypted payload version ${encryptedPayload.v} with algorithm ${encryptedPayload.alg}`
      );
    }

    const dataKeyPlaintext = await this.unwrapDataKey(
      encryptedPayload.kid,
      encryptedPayload.wrapped_dek
    );

    const ciphertextWithAuthTag = Buffer.from(encryptedPayload.ct, 'base64');
    const authTagStart = ciphertextWithAuthTag.length - AES_GCM_AUTH_TAG_LENGTH_BYTES;

    const decipher = createDecipheriv(
      'aes-256-gcm',
      dataKeyPlaintext,
      Buffer.from(encryptedPayload.nonce, 'base64')
    );
    decipher.setAuthTag(ciphertextWithAuthTag.subarray(authTagStart));

    return Buffer.concat([
      decipher.update(ciphertextWithAuthTag.subarray(0, authTagStart)),
      decipher.final(),
    ]);
  }

  private getCurrentDataKey(): Promise<DataKey> {
    const nowMs = performance.now();

    if (
      this.currentDataKey === undefined ||
      nowMs - this.currentDataKeyCreatedAtMs >= this.dataKeyRefreshIntervalMs
    ) {
      const generatedDataKey = this.generateDataKeyOrKeepCurrentOne(this.currentDataKey);

      this.currentDataKey = generatedDataKey;
      this.currentDataKeyCreatedAtMs = nowMs;

      generatedDataKey.catch(() => {
        if (this.currentDataKey === generatedDataKey) {
          this.currentDataKey = undefined;
        }
      });
    }

    return this.currentDataKey;
  }

  private async generateDataKeyOrKeepCurrentOne(
    currentDataKey: Promise<DataKey> | undefined
  ): Promise<DataKey> {
    try {
      return await this.keyProvider.generateDataKey();
    } catch (e) {
      if (currentDataKey === undefined) {
        throw e;
      }

      this.logger.error(
        'failed to generate a new data key, so the current one stays in use for another refresh interval',
        e instanceof Error ? e : new Error(String(e))
      );

      return currentDataKey;
    }
  }

  private unwrapDataKey(keyId: string, wrappedDataKeyBase64: string): Promise<Uint8Array> {
    const cacheKey = JSON.stringify([keyId, wrappedDataKeyBase64]);
    const cached = this.unwrappedDataKeysByWrappedDataKey.get(cacheKey);

    if (cached !== undefined) {
      this.unwrappedDataKeysByWrappedDataKey.delete(cacheKey);
      this.unwrappedDataKeysByWrappedDataKey.set(cacheKey, cached);
      return cached;
    }

    const unwrapped = Promise.resolve(
      this.keyProvider.unwrapDataKey(keyId, Buffer.from(wrappedDataKeyBase64, 'base64'))
    );

    if (this.unwrappedDataKeysByWrappedDataKey.size >= MAX_CACHED_UNWRAPPED_DATA_KEYS) {
      const leastRecentlyUsedCacheKey = this.unwrappedDataKeysByWrappedDataKey.keys().next().value;
      this.unwrappedDataKeysByWrappedDataKey.delete(leastRecentlyUsedCacheKey!);
    }

    this.unwrappedDataKeysByWrappedDataKey.set(cacheKey, unwrapped);

    unwrapped.catch(() => {
      if (this.unwrappedDataKeysByWrappedDataKey.get(cacheKey) === unwrapped) {
        this.unwrappedDataKeysByWrappedDataKey.delete(cacheKey);
      }
    });

    return unwrapped;
  }
}
