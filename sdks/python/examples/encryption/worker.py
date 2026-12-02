# > Key provider
import os

from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from pydantic import BaseModel

from hatchet_sdk import ClientConfig, Context, Hatchet
from hatchet_sdk.encryption import DataKey, KeyProvider, PayloadEncryptor

## Hard-coded for the example only. In production, keep this key in a KMS
## and call it from `generate_data_key` and `unwrap_data_key`.
HARD_CODED_KEY_ENCRYPTION_KEY = bytes.fromhex(
    "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
)
NONCE_LENGTH_BYTES = 12


class HardCodedKeyProvider(KeyProvider):
    def generate_data_key(self) -> DataKey:
        plaintext = AESGCM.generate_key(bit_length=256)
        nonce = os.urandom(NONCE_LENGTH_BYTES)
        wrapped = nonce + AESGCM(HARD_CODED_KEY_ENCRYPTION_KEY).encrypt(
            nonce, plaintext, None
        )

        return DataKey(key_id="hard-coded", plaintext=plaintext, wrapped=wrapped)

    def unwrap_data_key(self, key_id: str, wrapped: bytes) -> bytes:
        nonce, ciphertext = (
            wrapped[:NONCE_LENGTH_BYTES],
            wrapped[NONCE_LENGTH_BYTES:],
        )

        return AESGCM(HARD_CODED_KEY_ENCRYPTION_KEY).decrypt(nonce, ciphertext, None)


# !!

# > Client
payload_encryptor = PayloadEncryptor(HardCodedKeyProvider())

hatchet = Hatchet(config=ClientConfig(payload_encryptor=payload_encryptor))
# !!


# > Encrypted workflow
class PatientInput(BaseModel):
    patient_name: str
    diagnosis: str


class Summary(BaseModel):
    summary: str


encrypted_workflow = hatchet.workflow(
    name="encrypted-workflow",
    input_validator=PatientInput,
    encrypt_payloads=True,
)


@encrypted_workflow.task()
def summarize(input: PatientInput, ctx: Context) -> Summary:
    return Summary(summary=f"{input.patient_name}: {input.diagnosis}")


@encrypted_workflow.task(parents=[summarize])
def shout(input: PatientInput, ctx: Context) -> Summary:
    return Summary(summary=ctx.task_output(summarize).summary.upper())


# !!


def main() -> None:
    worker = hatchet.worker("encryption-worker", workflows=[encrypted_workflow])
    worker.start()


if __name__ == "__main__":
    main()
