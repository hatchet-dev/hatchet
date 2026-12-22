import { createCipheriv, createDecipheriv, randomBytes } from 'node:crypto';
import { DEFAULT_LOGGER } from '@clients/hatchet-client/hatchet-logger';
import { EncryptedPayload, EncryptedPayloadEnvelope } from './encrypted-payload';
import { JsonObject } from './types';

const AES_GCM_NONCE_LENGTH_BYTES = 12;
const AES_GCM_AUTH_TAG_LENGTH_BYTES = 16;
const MAX_CACHED_UNWRAPPED_DATA_KEYS = 1000;
const MAX_CACHED_CURRENT_DATA_KEYS = 1000;
const DEFAULT_DATA_KEY_REFRESH_INTERVAL_MS = 60 * 60 * 1000;
const DEFAULT_DATA_KEY_MAX_AGE_MS = 2 * 60 * 60 * 1000;

export type DataKey = {
  keyId: string;
  plaintext: Uint8Array;
  wrapped: Uint8Array;
};

/**
 * Wraps and unwraps data keys with a key the customer controls (e.g. a KMS key).
 * The SDK awaits its methods before it sends or reads a payload, so give the KMS client a short timeout.
 *
 * Rotating the wrapping key: every encrypted payload stores the `keyId` of the wrapping key its data key was wrapped with,
 * and Hatchet never re-encrypts a stored payload. To rotate, return the new wrapping key's id from `generateDataKey`
 * and keep unwrapping with whichever key `unwrapDataKey` is asked for.
 *
 * - Deploy the ability to unwrap with the new key to every process that reads payloads (workers and clients that
 *   wait for run results) before any process starts wrapping with it.
 * - Keep an old wrapping key usable for as long as Hatchet retains payloads encrypted under it.
 *   A payload whose wrapping key is deleted can never be decrypted.
 * - A process keeps data keys in memory for up to the encryptor's `dataKeyMaxAgeMs`, so a running process can
 *   keep encrypting and decrypting for that long after a wrapping key is disabled.
 */
export interface KeyProvider {
  /**
   * Choose which key encrypts a run, e.g. the id of the customer the run belongs to. Every run uses the same key if this
   * is not implemented.
   *
   * Called with the input when a run is triggered, and again on the worker to encrypt the outputs of the run's tasks,
   * so it must always return the same name for the same input. Called with the payload when an encrypted event is pushed.
   * Throw if the input does not identify a key: the run is then not triggered, or its task fails before it starts.
   * @param input - The run's input or the event's payload, as decoded from JSON.
   * @returns The name that is passed to `generateDataKey`. It is not sent to Hatchet.
   */
  getKeyName?(input: JsonObject): string | Promise<string>;

  /**
   * Generate a new 256-bit data key and wrap it with the current wrapping key for `keyName`.
   * @param keyName - The name that `getKeyName` returned, or `"default"` if it is not implemented.
   * @returns The data key, with the id of the wrapping key as its `keyId`.
   */
  generateDataKey(keyName: string): DataKey | Promise<DataKey>;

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

  /**
   * How long a data key can be used, for encryption or decryption, without the key provider generating or unwrapping it
   * again. This is how long a running process can keep using a wrapping key after access to it is revoked. Zero calls
   * the key provider for every payload. Defaults to two hours.
   */
  dataKeyMaxAgeMs?: number;
};

type CurrentDataKey = {
  dataKey: DataKey | undefined;
  createdAtMs: number;
  lastGenerationAttemptAtMs: number;
  beingGenerated: Promise<DataKey> | undefined;
};

type UnwrappedDataKey = {
  plaintext: Promise<Uint8Array>;
  unwrappedAtMs: number;
};

function deleteLeastRecentlyUsedIfFull(cache: Map<string, unknown>, maxSize: number) {
  if (cache.size >= maxSize) {
    cache.delete(cache.keys().next().value!);
  }
}

/**
 * Encrypts task inputs and outputs with AES-256-GCM before they leave the process, so the Hatchet engine only stores ciphertext.
 *
 * Each process generates one data key per key name (see `KeyProvider.getKeyName`) and reuses it for encryption. The first encryption
 * after the key is `dataKeyRefreshIntervalMs` old generates a new one. If the key provider fails then, the process
 * logs the error and keeps the key it has for another `dataKeyRefreshIntervalMs`, until the key is `dataKeyMaxAgeMs` old.
 * After that, or when it has no key yet, it throws.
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
 * Decrypting costs one key provider call per data key the process has not unwrapped in the last `dataKeyMaxAgeMs`.
 */
export class PayloadEncryptor {
  private readonly keyProvider: KeyProvider;
  private readonly dataKeyRefreshIntervalMs: number;
  private readonly dataKeyMaxAgeMs: number;
  private readonly logger = DEFAULT_LOGGER('PayloadEncryptor');

  private readonly currentDataKeysByKeyName = new Map<string, CurrentDataKey>();
  private readonly unwrappedDataKeysByWrappedDataKey = new Map<string, UnwrappedDataKey>();

  /**
   * @param keyProvider - The provider that generates and unwraps data keys, e.g. with the customer's KMS.
   * @param options - How often to generate a new data key, and how long a data key can be used.
   */
  constructor(keyProvider: KeyProvider, options: PayloadEncryptorOptions = {}) {
    this.keyProvider = keyProvider;
    this.dataKeyRefreshIntervalMs =
      options.dataKeyRefreshIntervalMs ?? DEFAULT_DATA_KEY_REFRESH_INTERVAL_MS;
    this.dataKeyMaxAgeMs = options.dataKeyMaxAgeMs ?? DEFAULT_DATA_KEY_MAX_AGE_MS;
  }

  async getKeyName(input: unknown): Promise<string> {
    if (!this.keyProvider.getKeyName) {
      return 'default';
    }

    const keyName: unknown = await this.keyProvider.getKeyName((input ?? {}) as JsonObject);

    if (typeof keyName !== 'string') {
      throw new TypeError(
        `\`getKeyName\` must return a string, but it returned a value of type ${typeof keyName}`
      );
    }

    return keyName;
  }

  async encryptInput(serializedInput: string): Promise<EncryptedPayloadEnvelope> {
    const input = this.keyProvider.getKeyName ? JSON.parse(serializedInput) : undefined;

    return this.encrypt(serializedInput, await this.getKeyName(input));
  }

  async encrypt(
    serializedPayload: string | Uint8Array,
    keyName: string
  ): Promise<EncryptedPayloadEnvelope> {
    const dataKey = await this.getCurrentDataKey(keyName);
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

  private async getCurrentDataKey(keyName: string): Promise<DataKey> {
    const nowMs = performance.now();
    const current = this.currentDataKeysByKeyName.get(keyName) ?? {
      dataKey: undefined,
      createdAtMs: 0,
      lastGenerationAttemptAtMs: 0,
      beingGenerated: undefined,
    };

    this.currentDataKeysByKeyName.delete(keyName);
    deleteLeastRecentlyUsedIfFull(this.currentDataKeysByKeyName, MAX_CACHED_CURRENT_DATA_KEYS);
    this.currentDataKeysByKeyName.set(keyName, current);

    const usableDataKey =
      nowMs - current.createdAtMs < this.dataKeyMaxAgeMs ? current.dataKey : undefined;

    if (
      usableDataKey !== undefined &&
      nowMs - current.lastGenerationAttemptAtMs < this.dataKeyRefreshIntervalMs
    ) {
      return usableDataKey;
    }

    current.beingGenerated ??= this.generateDataKey(keyName, current, nowMs).finally(() => {
      current.beingGenerated = undefined;
    });

    try {
      return await current.beingGenerated;
    } catch (e) {
      if (usableDataKey === undefined) {
        throw e;
      }

      this.logger.error(
        'failed to generate a new data key, so the current one stays in use until the next attempt or until it reaches its maximum age',
        e instanceof Error ? e : new Error(String(e))
      );

      return usableDataKey;
    }
  }

  private async generateDataKey(
    keyName: string,
    current: CurrentDataKey,
    nowMs: number
  ): Promise<DataKey> {
    current.lastGenerationAttemptAtMs = nowMs;

    const dataKey = await this.keyProvider.generateDataKey(keyName);

    current.dataKey = dataKey;
    current.createdAtMs = nowMs;

    return dataKey;
  }

  private unwrapDataKey(keyId: string, wrappedDataKeyBase64: string): Promise<Uint8Array> {
    const nowMs = performance.now();
    const cacheKey = JSON.stringify([keyId, wrappedDataKeyBase64]);
    const cached = this.unwrappedDataKeysByWrappedDataKey.get(cacheKey);

    this.unwrappedDataKeysByWrappedDataKey.delete(cacheKey);

    if (cached !== undefined && nowMs - cached.unwrappedAtMs < this.dataKeyMaxAgeMs) {
      this.unwrappedDataKeysByWrappedDataKey.set(cacheKey, cached);
      return cached.plaintext;
    }

    const unwrapped = {
      plaintext: Promise.resolve(
        this.keyProvider.unwrapDataKey(keyId, Buffer.from(wrappedDataKeyBase64, 'base64'))
      ),
      unwrappedAtMs: nowMs,
    };

    deleteLeastRecentlyUsedIfFull(
      this.unwrappedDataKeysByWrappedDataKey,
      MAX_CACHED_UNWRAPPED_DATA_KEYS
    );
    this.unwrappedDataKeysByWrappedDataKey.set(cacheKey, unwrapped);

    unwrapped.plaintext.catch(() => {
      if (this.unwrappedDataKeysByWrappedDataKey.get(cacheKey) === unwrapped) {
        this.unwrappedDataKeysByWrappedDataKey.delete(cacheKey);
      }
    });

    return unwrapped.plaintext;
  }
}
