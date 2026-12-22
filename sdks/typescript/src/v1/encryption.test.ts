import { z } from 'zod/v4';
import { serializePayload } from '@hatchet/util/serialize-payload';
import { DataKey, KeyProvider, PayloadEncryptor } from './encryption';
import { decryptPayloadIfEncrypted, validatePayload } from './encrypted-payload';
import { JsonObject } from './types';

class XorKeyProvider implements KeyProvider {
  constructor(
    private readonly wrappingKeysById: Record<string, number>,
    private readonly currentKeyId: string
  ) {}

  generateDataKey(): DataKey {
    const plaintext = Uint8Array.from({ length: 32 }, (_, index) => index);

    return {
      keyId: this.currentKeyId,
      plaintext,
      wrapped: this.xor(plaintext, this.currentKeyId),
    };
  }

  unwrapDataKey(keyId: string, wrapped: Uint8Array): Uint8Array {
    return this.xor(wrapped, keyId);
  }

  private xor(data: Uint8Array, keyId: string): Uint8Array {
    if (!(keyId in this.wrappingKeysById)) {
      throw new Error(`no wrapping key ${keyId}`);
    }

    return data.map((byte) => byte ^ this.wrappingKeysById[keyId]);
  }
}

class PerCustomerXorKeyProvider extends XorKeyProvider {
  constructor(private readonly wrappingKeysByCustomerId: Record<string, number>) {
    super(wrappingKeysByCustomerId, '');
  }

  getKeyName(input: JsonObject): string {
    return input.customerId as string;
  }

  generateDataKey(keyName?: string): DataKey {
    return new XorKeyProvider(this.wrappingKeysByCustomerId, keyName!).generateDataKey();
  }
}

describe('payload encryption', () => {
  it('decrypts a payload encrypted before a wrapping key rotation after it', async () => {
    const wrappingKeysById = { old: 0x11, new: 0x22 };

    const storedBeforeRotation = await new PayloadEncryptor(
      new XorKeyProvider(wrappingKeysById, 'old')
    ).encryptInput('{"summary": "before"}');

    const encryptorAfterRotation = new PayloadEncryptor(
      new XorKeyProvider(wrappingKeysById, 'new')
    );
    const storedAfterRotation = await encryptorAfterRotation.encryptInput('{"summary": "after"}');

    expect(storedAfterRotation.__hatchet_encrypted_payload.kid).toBe('new');
    expect(await decryptPayloadIfEncrypted(storedBeforeRotation, encryptorAfterRotation)).toEqual({
      summary: 'before',
    });
    expect(await decryptPayloadIfEncrypted(storedAfterRotation, encryptorAfterRotation)).toEqual({
      summary: 'after',
    });
  });

  it('decrypts a payload encrypted by the Python SDK', async () => {
    const encryptedByPythonSdk = {
      __hatchet_encrypted_payload: {
        v: 1,
        alg: 'AES-256-GCM',
        kid: 'old',
        wrapped_dek: 'ERATEhUUFxYZGBsaHRwfHgEAAwIFBAcGCQgLCg0MDw4=',
        nonce: 'hyoNHZUyPEE9xlmo',
        ct: 'pZuxpq6a/G2B0J5XVYVpqsIIy3Xxnea2SHEZ31VwsqW7zCGh5g==',
      },
    };

    const encryptor = new PayloadEncryptor(new XorKeyProvider({ old: 0x11 }, 'old'));

    expect(await decryptPayloadIfEncrypted(encryptedByPythonSdk, encryptor)).toEqual({
      summary: 'before',
    });
  });

  it("stops only the revoked customer's payloads at the max age", async () => {
    jest.useFakeTimers();

    try {
      const wrappingKeysByCustomerId: Record<string, number> = { revoked: 0x11, active: 0x22 };
      const encryptor = new PayloadEncryptor(
        new PerCustomerXorKeyProvider(wrappingKeysByCustomerId),
        { dataKeyRefreshIntervalMs: 60 * 60 * 1000, dataKeyMaxAgeMs: 2 * 60 * 60 * 1000 }
      );
      const revokedInput = '{"customerId": "revoked"}';
      const stored = await encryptor.encryptInput(revokedInput);
      await decryptPayloadIfEncrypted(stored, encryptor);

      delete wrappingKeysByCustomerId.revoked;

      jest.advanceTimersByTime(1.5 * 60 * 60 * 1000);
      await encryptor.encryptInput(revokedInput);
      expect(await decryptPayloadIfEncrypted(stored, encryptor)).toEqual({ customerId: 'revoked' });

      jest.advanceTimersByTime(0.5 * 60 * 60 * 1000);
      await expect(encryptor.encryptInput(revokedInput)).rejects.toThrow('no wrapping key');
      await expect(decryptPayloadIfEncrypted(stored, encryptor)).rejects.toThrow('no wrapping key');

      const storedForActiveCustomer = await encryptor.encryptInput('{"customerId": "active"}');
      expect(storedForActiveCustomer.__hatchet_encrypted_payload.kid).toBe('active');
    } finally {
      jest.useRealTimers();
    }
  });

  it('reports no payload data in the validation error of an encrypted payload', () => {
    const plaintext = 'ANNA KARENINA';
    const summarySchema = z.object({
      summary: z.string().superRefine((summary, ctx) => {
        ctx.addIssue({ code: 'custom', message: `rejected ${summary}` });
      }),
      count: z.number(),
      countsByName: z.record(z.string(), z.number()),
    });

    let taskError: Error | undefined;
    try {
      validatePayload(
        summarySchema,
        { summary: plaintext, countsByName: { [plaintext]: 'many' } },
        true
      );
    } catch (e) {
      taskError = new Error(`wrapped by the task: ${(e as Error).message}`, { cause: e });
    }

    // What the worker sends to the engine when a task fails.
    const serialized = serializePayload({ message: taskError?.message, stack: taskError?.stack });

    expect(serialized).toContain('3 validation error(s): custom, invalid_type, invalid_type');
    expect(serialized).not.toContain(plaintext);
  });
});
