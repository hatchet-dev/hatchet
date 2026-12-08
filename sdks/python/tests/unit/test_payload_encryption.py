import json

from hatchet_sdk.encryption import (
    DataKey,
    KeyProvider,
    PayloadEncryptor,
    decrypt_payload_if_encrypted,
)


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

    stored_before_rotation = json.loads(
        PayloadEncryptor(XorKeyProvider(wrapping_keys_by_id, current_key_id="old"))
        .encrypt(b'{"summary": "before"}')
        .model_dump_json(by_alias=True)
    )

    encryptor_after_rotation = PayloadEncryptor(
        XorKeyProvider(wrapping_keys_by_id, current_key_id="new")
    )
    stored_after_rotation = json.loads(
        encryptor_after_rotation.encrypt(b'{"summary": "after"}').model_dump_json(
            by_alias=True
        )
    )

    assert stored_after_rotation["__hatchet_encrypted_payload"]["kid"] == "new"
    assert decrypt_payload_if_encrypted(
        stored_before_rotation, encryptor_after_rotation
    ) == {"summary": "before"}
    assert decrypt_payload_if_encrypted(
        stored_after_rotation, encryptor_after_rotation
    ) == {"summary": "after"}
