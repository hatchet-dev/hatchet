# > Key provider
import os
from datetime import timedelta

from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from pydantic import BaseModel

from hatchet_sdk import ClientConfig, Context, DurableContext, Hatchet
from hatchet_sdk.encryption import DataKey, KeyProvider, PayloadEncryptor

## Hard-coded for the example only. In production, keep these keys in a KMS
## and call it from `generate_data_key` and `unwrap_data_key`.
##
## To rotate, add a key here and deploy that everywhere payloads are read, then
## change `CURRENT_KEY_ENCRYPTION_KEY_ID`. The old key stays in the mapping,
## because payloads encrypted before the rotation still need it.
HARD_CODED_KEY_ENCRYPTION_KEYS_BY_ID = {
    "2026-06": bytes.fromhex(
        "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
    ),
    "2026-12": bytes.fromhex(
        "202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f"
    ),
}
CURRENT_KEY_ENCRYPTION_KEY_ID = "2026-12"
NONCE_LENGTH_BYTES = 12


class HardCodedKeyProvider(KeyProvider):
    def generate_data_key(self, key_name: str) -> DataKey:
        plaintext = AESGCM.generate_key(bit_length=256)
        nonce = os.urandom(NONCE_LENGTH_BYTES)
        key_encryption_key = HARD_CODED_KEY_ENCRYPTION_KEYS_BY_ID[
            CURRENT_KEY_ENCRYPTION_KEY_ID
        ]
        wrapped = nonce + AESGCM(key_encryption_key).encrypt(nonce, plaintext, None)

        return DataKey(
            key_id=CURRENT_KEY_ENCRYPTION_KEY_ID, plaintext=plaintext, wrapped=wrapped
        )

    def unwrap_data_key(self, key_id: str, wrapped: bytes) -> bytes:
        nonce, ciphertext = (
            wrapped[:NONCE_LENGTH_BYTES],
            wrapped[NONCE_LENGTH_BYTES:],
        )

        return AESGCM(HARD_CODED_KEY_ENCRYPTION_KEYS_BY_ID[key_id]).decrypt(
            nonce, ciphertext, None
        )


# !!

# > Client
payload_encryptor = PayloadEncryptor(HardCodedKeyProvider())

hatchet = Hatchet(config=ClientConfig(payload_encryptor=payload_encryptor))
# !!


# > Encrypted workflow
class EncryptedInput(BaseModel):
    name: str
    role: str


class Summary(BaseModel):
    summary: str


encrypted_workflow = hatchet.workflow(
    name="encrypted-workflow",
    input_validator=EncryptedInput,
    encrypt_payloads=True,
)


@encrypted_workflow.task()
def summarize(input: EncryptedInput, ctx: Context) -> Summary:
    return Summary(summary=f"{input.name}: {input.role}")


@encrypted_workflow.task(parents=[summarize])
def shout(input: EncryptedInput, ctx: Context) -> Summary:
    return Summary(summary=ctx.task_output(summarize).summary.upper())


# !!


@hatchet.task(encrypt_payloads=True)
def encrypted_child(input: None, ctx: Context) -> Summary:
    return Summary(summary="anna karenina: child")


@hatchet.durable_task(encrypt_payloads=True)
async def durable_parent_of_encrypted_child(
    input: None, ctx: DurableContext
) -> Summary:
    child_output = await encrypted_child.aio_run()

    return Summary(summary=child_output.summary.upper())


ENCRYPTED_EVENT_KEY = "encryption:summarize"


class EncryptedEventWaiterInput(BaseModel):
    scope: str


@hatchet.durable_task(input_validator=EncryptedEventWaiterInput, encrypt_payloads=True)
async def wait_for_encrypted_event(
    input: EncryptedEventWaiterInput, ctx: DurableContext
) -> Summary:
    event = await ctx.aio_wait_for_event(
        ENCRYPTED_EVENT_KEY,
        payload_validator=EncryptedInput,
        scope=input.scope,
        lookback_window=timedelta(minutes=1),
    )

    return Summary(summary=f"{event.payload.name}: {event.payload.role}")


def main() -> None:
    worker = hatchet.worker(
        "encryption-worker",
        workflows=[
            encrypted_workflow,
            encrypted_child,
            durable_parent_of_encrypted_child,
            wait_for_encrypted_event,
        ],
    )
    worker.start()


if __name__ == "__main__":
    main()
