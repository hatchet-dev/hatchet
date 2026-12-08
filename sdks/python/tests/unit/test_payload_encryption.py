import pytest
from pydantic import BaseModel, TypeAdapter, field_validator

from hatchet_sdk.encryption import (
    DataKey,
    KeyProvider,
    PayloadEncryptor,
    decrypt_payload_if_encrypted,
    validate_payload,
)
from hatchet_sdk.exceptions import TaskRunError


class XorKeyProvider(KeyProvider):
    def __init__(
        self, wrapping_keys_by_id: dict[str, int], current_key_id: str
    ) -> None:
        self.wrapping_keys_by_id = wrapping_keys_by_id
        self.current_key_id = current_key_id

    def generate_data_key(self) -> DataKey:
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


def test_payload_encrypted_before_wrapping_key_rotation_decrypts_after_it() -> None:
    wrapping_keys_by_id = {"old": 0x11, "new": 0x22}

    stored_before_rotation = PayloadEncryptor(
        XorKeyProvider(wrapping_keys_by_id, current_key_id="old")
    ).encrypt(b'{"summary": "before"}')

    encryptor_after_rotation = PayloadEncryptor(
        XorKeyProvider(wrapping_keys_by_id, current_key_id="new")
    )
    stored_after_rotation = encryptor_after_rotation.encrypt(b'{"summary": "after"}')

    assert stored_after_rotation["__hatchet_encrypted_payload"]["kid"] == "new"
    assert decrypt_payload_if_encrypted(
        stored_before_rotation, encryptor_after_rotation
    ) == {"summary": "before"}
    assert decrypt_payload_if_encrypted(
        stored_after_rotation, encryptor_after_rotation
    ) == {"summary": "after"}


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
