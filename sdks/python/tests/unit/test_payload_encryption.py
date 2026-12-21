import json
from datetime import timedelta
from typing import Any
from unittest.mock import MagicMock

import pytest
from pydantic import BaseModel, TypeAdapter, field_validator

from hatchet_sdk import Context, Hatchet
from hatchet_sdk.encryption import (
    DataKey,
    KeyProvider,
    PayloadEncryptor,
    decrypt_payload_if_encrypted,
    validate_payload,
)
from hatchet_sdk.exceptions import TaskRunError
from hatchet_sdk.runnables.action import ActionPayload, ActionType, BatchItemData
from hatchet_sdk.runnables.types import BatchMemberId
from tests.unit.test_runner_slot_counting import _make_action, _make_runner


class XorKeyProvider(KeyProvider):
    def __init__(
        self, wrapping_keys_by_id: dict[str, int], current_key_id: str
    ) -> None:
        self.wrapping_keys_by_id = wrapping_keys_by_id
        self.current_key_id = current_key_id

    def generate_data_key(self, key_name: str) -> DataKey:
        plaintext = bytes(range(32))

        return DataKey(
            key_id=self.current_key_id,
            plaintext=plaintext,
            wrapped=self._xor(plaintext, self.current_key_id),
        )

    def unwrap_data_key(self, key_id: str, wrapped: bytes) -> bytes:
        return self._xor(wrapped, key_id)

    def _xor(self, data: bytes, key_id: str) -> bytes:
        return bytes(byte ^ self.wrapping_keys_by_id[key_id] for byte in data)


class PerCustomerXorKeyProvider(KeyProvider):
    def __init__(self, wrapping_keys_by_customer_id: dict[str, int]) -> None:
        self.wrapping_keys_by_customer_id = wrapping_keys_by_customer_id

    def get_key_name(self, input: dict[str, Any]) -> str:
        return input["customer_id"]  # type: ignore[no-any-return]

    def generate_data_key(self, key_name: str) -> DataKey:
        return XorKeyProvider(
            self.wrapping_keys_by_customer_id, current_key_id=key_name
        ).generate_data_key(key_name)

    def unwrap_data_key(self, key_id: str, wrapped: bytes) -> bytes:
        return XorKeyProvider(
            self.wrapping_keys_by_customer_id, current_key_id=key_id
        ).unwrap_data_key(key_id, wrapped)


def test_payload_encrypted_before_wrapping_key_rotation_decrypts_after_it() -> None:
    wrapping_keys_by_id = {"old": 0x11, "new": 0x22}

    stored_before_rotation = PayloadEncryptor(
        XorKeyProvider(wrapping_keys_by_id, current_key_id="old")
    ).encrypt_input(b'{"summary": "before"}')

    encryptor_after_rotation = PayloadEncryptor(
        XorKeyProvider(wrapping_keys_by_id, current_key_id="new")
    )
    stored_after_rotation = encryptor_after_rotation.encrypt_input(
        b'{"summary": "after"}'
    )

    assert stored_after_rotation["__hatchet_encrypted_payload"]["kid"] == "new"
    assert decrypt_payload_if_encrypted(
        stored_before_rotation, encryptor_after_rotation
    ) == {"summary": "before"}
    assert decrypt_payload_if_encrypted(
        stored_after_rotation, encryptor_after_rotation
    ) == {"summary": "after"}


def test_revoking_one_customers_key_stops_only_that_customer_at_the_max_age(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    seconds_since_start = 0.0
    monkeypatch.setattr(
        "hatchet_sdk.encryption.time.monotonic", lambda: 1000.0 + seconds_since_start
    )

    wrapping_keys_by_customer_id = {"revoked": 0x11, "active": 0x22}
    encryptor = PayloadEncryptor(
        PerCustomerXorKeyProvider(wrapping_keys_by_customer_id),
        data_key_refresh_interval=timedelta(hours=1),
        data_key_max_age=timedelta(hours=2),
    )
    revoked_input = b'{"customer_id": "revoked"}'
    active_input = b'{"customer_id": "active"}'

    stored = encryptor.encrypt_input(revoked_input)
    decrypt_payload_if_encrypted(stored, encryptor)

    del wrapping_keys_by_customer_id["revoked"]

    seconds_since_start = 1.5 * 60 * 60
    encryptor.encrypt_input(revoked_input)
    assert decrypt_payload_if_encrypted(stored, encryptor) == {"customer_id": "revoked"}

    seconds_since_start = 2 * 60 * 60
    with pytest.raises(KeyError):
        encryptor.encrypt_input(revoked_input)
    with pytest.raises(KeyError):
        decrypt_payload_if_encrypted(stored, encryptor)

    assert decrypt_payload_if_encrypted(
        encryptor.encrypt_input(active_input), encryptor
    ) == {"customer_id": "active"}


@pytest.mark.asyncio(loop_scope="session")
async def test_broadcast_batch_output_is_encrypted_with_each_members_own_key(
    hatchet: Hatchet,
) -> None:
    encryptor = PayloadEncryptor(
        PerCustomerXorKeyProvider({"customer-1": 0x11, "customer-2": 0x22})
    )
    client = Hatchet(
        config=hatchet.config.model_copy(update={"payload_encryptor": encryptor})
    )

    @client.workflow(
        name="encrypted-broadcast",
        input_validator=dict[str, str],
        encrypt_payloads=True,
    ).batch_task(batch_max_size=2, broadcast_output=True)
    async def broadcast(
        tasks: dict[BatchMemberId, dict[str, str]], ctx: Context
    ) -> dict[str, int]:
        for task_input in tasks.values():
            task_input["customer_id"] = "changed-by-the-task"

        return {"count": len(tasks)}

    runner = _make_runner(client, broadcast)
    await runner.handle_start_batch(
        _make_action(
            broadcast,
            ActionType.START_BATCH,
            batch_id="batch",
            batch_items={
                customer_id: BatchItemData(
                    payload=ActionPayload(
                        input=encryptor.encrypt_input(
                            json.dumps({"customer_id": customer_id}).encode()
                        )
                    ),
                    workflow_run_id=customer_id,
                )
                for customer_id in ("customer-1", "customer-2")
            },
        )
    )

    assert isinstance(runner.event_queue, MagicMock)
    event = runner.event_queue.put.call_args.args[0]
    outputs = {
        item.task_run_external_id: json.loads(item.payload) for item in event.items
    }

    assert {
        customer_id: output["__hatchet_encrypted_payload"]["kid"]
        for customer_id, output in outputs.items()
    } == {"customer-1": "customer-1", "customer-2": "customer-2"}
    assert [
        decrypt_payload_if_encrypted(output, encryptor) for output in outputs.values()
    ] == [{"count": 2}, {"count": 2}]


def test_validation_error_of_encrypted_payload_reports_no_payload_data() -> None:
    class Summary(BaseModel):
        summary: str
        count: int
        counts_by_name: dict[str, int]

        @field_validator("summary")
        @classmethod
        def reject_every_summary(cls, summary: str) -> str:
            raise ValueError(f"rejected {summary}")

    ## Built at runtime, because the traceback quotes the source lines of this test.
    plaintext = "anna karenina".upper()

    def fail_validation() -> None:
        try:
            validate_payload(
                TypeAdapter(Summary),
                {"summary": plaintext, "counts_by_name": {plaintext: "many"}},
                hide_input_values_in_errors=True,
            )
        except ValueError as e:
            raise RuntimeError(f"wrapped by the task: {e}") from e

    with pytest.raises(RuntimeError) as exc_info:
        fail_validation()

    serialized = TaskRunError._from_exception(exc_info.value, None)._serialize(
        include_metadata=True
    )

    assert (
        "3 validation error(s) for Summary: value_error, missing, int_parsing"
        in serialized
    )
    assert plaintext not in serialized
