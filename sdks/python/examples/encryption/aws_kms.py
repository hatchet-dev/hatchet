# pyright: basic
import os

import boto3  # type: ignore[import-untyped]
from botocore.config import Config  # type: ignore[import-untyped]

from hatchet_sdk import ClientConfig, Hatchet
from hatchet_sdk.encryption import DataKey, KeyProvider, PayloadEncryptor


# > AWS KMS key provider
class AwsKmsKeyProvider(KeyProvider):
    def __init__(self, key_id: str) -> None:
        self.key_id = key_id

        ## The SDK calls the key provider synchronously, so fail fast instead of
        ## blocking the worker for boto3's default 60 second timeouts.
        self.kms = boto3.client(
            "kms",
            config=Config(
                connect_timeout=2,
                read_timeout=2,
                retries={"mode": "standard", "max_attempts": 2},
            ),
        )

    def generate_data_key(self, key_name: str) -> DataKey:
        response = self.kms.generate_data_key(KeyId=self.key_id, KeySpec="AES_256")

        ## The response's `KeyId` is the ARN of the KMS key that wrapped the data key,
        ## even if `self.key_id` is an alias.
        return DataKey(
            key_id=response["KeyId"],
            plaintext=response["Plaintext"],
            wrapped=response["CiphertextBlob"],
        )

    def unwrap_data_key(self, key_id: str, wrapped: bytes) -> bytes:
        response = self.kms.decrypt(KeyId=key_id, CiphertextBlob=wrapped)

        return bytes(response["Plaintext"])


# !!

# > Client with AWS KMS
hatchet = Hatchet(
    config=ClientConfig(
        payload_encryptor=PayloadEncryptor(
            AwsKmsKeyProvider(key_id=os.environ["HATCHET_PAYLOAD_KMS_KEY_ID"])
        )
    )
)
# !!
