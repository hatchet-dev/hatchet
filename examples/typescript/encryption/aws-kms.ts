import { DecryptCommand, GenerateDataKeyCommand, KMSClient } from '@aws-sdk/client-kms';
import { DataKey, HatchetClient, KeyProvider, PayloadEncryptor } from '@hatchet-dev/typescript-sdk/v1';

// > AWS KMS key provider
class AwsKmsKeyProvider implements KeyProvider {
  private readonly kms: KMSClient;

  constructor(private readonly keyId: string) {
    // The SDK waits for the key provider before it sends or reads a payload, so fail fast
    // instead of blocking a task for the AWS SDK's default timeouts and retries.
    this.kms = new KMSClient({
      requestHandler: { connectionTimeout: 2_000, requestTimeout: 2_000 },
      retryMode: 'standard',
      maxAttempts: 2,
    });
  }

  async generateDataKey(): Promise<DataKey> {
    const response = await this.kms.send(
      new GenerateDataKeyCommand({ KeyId: this.keyId, KeySpec: 'AES_256' })
    );

    // The response's `KeyId` is the ARN of the KMS key that wrapped the data key,
    // even if `this.keyId` is an alias.
    return {
      keyId: response.KeyId!,
      plaintext: response.Plaintext!,
      wrapped: response.CiphertextBlob!,
    };
  }

  async unwrapDataKey(keyId: string, wrapped: Uint8Array): Promise<Uint8Array> {
    const response = await this.kms.send(
      new DecryptCommand({ KeyId: keyId, CiphertextBlob: wrapped })
    );

    return response.Plaintext!;
  }
}

// > Client with AWS KMS
export const hatchet = HatchetClient.init({
  payload_encryptor: new PayloadEncryptor(
    new AwsKmsKeyProvider(process.env.HATCHET_PAYLOAD_KMS_KEY_ID!)
  ),
});
