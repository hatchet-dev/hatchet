import json
import os
import threading
import time
from abc import ABC, abstractmethod
from base64 import urlsafe_b64decode, urlsafe_b64encode
from collections import OrderedDict
from datetime import timedelta
from typing import TYPE_CHECKING, Any, Literal, TypeVar, cast

from pydantic import (
    BaseModel,
    ConfigDict,
    Field,
    JsonValue,
    TypeAdapter,
    ValidationError,
)

from hatchet_sdk.exceptions import PayloadDecryptionError
from hatchet_sdk.serde import HATCHET_PYDANTIC_SENTINEL

if TYPE_CHECKING:
    from pydantic_core import InitErrorDetails

TPayload = TypeVar("TPayload")

AES_GCM_NONCE_LENGTH_BYTES = 12


class DataKey(BaseModel):
    key_id: str
    plaintext: bytes
    wrapped: bytes


class EncryptedPayload(BaseModel):
    v: Literal[1] = 1
    alg: Literal["AES-256-GCM"] = "AES-256-GCM"
    kid: str
    wrapped_dek: str
    nonce: str
    ct: str


class EncryptedPayloadEnvelope(BaseModel):
    model_config = ConfigDict(populate_by_name=True)

    encrypted_payload: EncryptedPayload = Field(
        validation_alias="__hatchet_encrypted_payload",
        serialization_alias="__hatchet_encrypted_payload",
    )


class KeyProvider(ABC):
    """
    Wraps and unwraps data keys with a key the customer controls (e.g. a KMS key).
    Implementations must be picklable, because the client config is copied into the worker's action listener process.

    Rotating the wrapping key: every encrypted payload stores the `key_id` of the wrapping key its data key was wrapped with,
    and Hatchet never re-encrypts a stored payload. To rotate, return the new wrapping key's id from `generate_data_key`
    and keep unwrapping with whichever key `unwrap_data_key` is asked for.

    - Deploy the ability to unwrap with the new key to every process that reads payloads (workers and clients that
      fetch runs or results) before any process starts wrapping with it.
    - Keep an old wrapping key usable for as long as Hatchet retains payloads encrypted under it.
      A payload whose wrapping key is deleted can never be decrypted.
    - A process keeps the data keys it has already unwrapped in memory, so disabling a wrapping key
      only stops a running process from decrypting data keys it has not seen yet.
    """

    @abstractmethod
    def generate_data_key(self) -> DataKey:
        """
        Generate a new data key and wrap it with the current wrapping key.

        :return: The data key, with the id of the wrapping key as its `key_id`.
        """

    @abstractmethod
    def unwrap_data_key(self, key_id: str, wrapped: bytes) -> bytes:
        """
        Unwrap a data key with the wrapping key it was wrapped with, which is not necessarily the current one.

        :param key_id: The `key_id` that `generate_data_key` returned when this data key was generated.
        :param wrapped: The wrapped data key.

        :return: The plaintext data key.
        """


class PayloadEncryptor:
    """
    Encrypts task inputs and outputs with AES-256-GCM before they leave the process, so the Hatchet engine only stores ciphertext.

    Each process generates one data key from the `KeyProvider` and reuses it for encryption. The first encryption
    after the key is `data_key_refresh_interval` old generates a new one, and raises if the key provider fails.

    Decrypting costs one key provider call per data key the process has not seen before
    (i.e. roughly one per producing process per `data_key_refresh_interval`).

    :param key_provider: The provider that generates and unwraps data keys, e.g. with the customer's KMS.
    :param data_key_refresh_interval: How long to use a data key for encryption before generating a new one.
    :param max_cached_unwrapped_data_keys: How many unwrapped data keys to keep in memory for decryption.
    """

    def __init__(
        self,
        key_provider: KeyProvider,
        data_key_refresh_interval: timedelta = timedelta(minutes=5),
        max_cached_unwrapped_data_keys: int = 1000,
    ) -> None:
        self._key_provider = key_provider
        self._data_key_refresh_interval = data_key_refresh_interval
        self._max_cached_unwrapped_data_keys = max_cached_unwrapped_data_keys

        self._current_data_key_lock = threading.Lock()
        self._current_data_key: DataKey | None = None
        self._current_data_key_created_at_monotonic = 0.0

        self._unwrapped_data_keys_lock = threading.Lock()
        self._unwrapped_data_keys_by_wrapped_key: OrderedDict[bytes, bytes] = (
            OrderedDict()
        )

    def __reduce__(
        self,
    ) -> tuple[type["PayloadEncryptor"], tuple[KeyProvider, timedelta, int]]:
        return (
            PayloadEncryptor,
            (
                self._key_provider,
                self._data_key_refresh_interval,
                self._max_cached_unwrapped_data_keys,
            ),
        )

    def encrypt(self, serialized_payload: bytes) -> EncryptedPayloadEnvelope:
        from cryptography.hazmat.primitives.ciphers.aead import AESGCM

        data_key = self._get_current_data_key()
        nonce = os.urandom(AES_GCM_NONCE_LENGTH_BYTES)

        return EncryptedPayloadEnvelope(
            encrypted_payload=EncryptedPayload(
                kid=data_key.key_id,
                wrapped_dek=urlsafe_b64encode(data_key.wrapped).decode("ascii"),
                nonce=urlsafe_b64encode(nonce).decode("ascii"),
                ct=urlsafe_b64encode(
                    AESGCM(data_key.plaintext).encrypt(nonce, serialized_payload, None)
                ).decode("ascii"),
            )
        )

    def decrypt(self, envelope: EncryptedPayloadEnvelope) -> bytes:
        from cryptography.hazmat.primitives.ciphers.aead import AESGCM

        encrypted_payload = envelope.encrypted_payload
        data_key_plaintext = self._unwrap_data_key(
            encrypted_payload.kid, urlsafe_b64decode(encrypted_payload.wrapped_dek)
        )

        return AESGCM(data_key_plaintext).decrypt(
            urlsafe_b64decode(encrypted_payload.nonce),
            urlsafe_b64decode(encrypted_payload.ct),
            None,
        )

    def _get_current_data_key(self) -> DataKey:
        with self._current_data_key_lock:
            if (
                self._current_data_key is None
                or time.monotonic() - self._current_data_key_created_at_monotonic
                >= self._data_key_refresh_interval.total_seconds()
            ):
                self._current_data_key = self._key_provider.generate_data_key()
                self._current_data_key_created_at_monotonic = time.monotonic()
                self._cache_unwrapped_data_key(
                    self._current_data_key.wrapped, self._current_data_key.plaintext
                )

            return self._current_data_key

    def _unwrap_data_key(self, key_id: str, wrapped: bytes) -> bytes:
        with self._unwrapped_data_keys_lock:
            cached = self._unwrapped_data_keys_by_wrapped_key.get(wrapped)

            if cached is not None:
                self._unwrapped_data_keys_by_wrapped_key.move_to_end(wrapped)
                return cached

        plaintext = self._key_provider.unwrap_data_key(key_id, wrapped)
        self._cache_unwrapped_data_key(wrapped, plaintext)

        return plaintext

    def _cache_unwrapped_data_key(self, wrapped: bytes, plaintext: bytes) -> None:
        with self._unwrapped_data_keys_lock:
            self._unwrapped_data_keys_by_wrapped_key[wrapped] = plaintext
            self._unwrapped_data_keys_by_wrapped_key.move_to_end(wrapped)

            while (
                len(self._unwrapped_data_keys_by_wrapped_key)
                > self._max_cached_unwrapped_data_keys
            ):
                self._unwrapped_data_keys_by_wrapped_key.popitem(last=False)


def decrypt_payload_if_encrypted(
    payload: JsonValue,
    payload_encryptor: PayloadEncryptor | None,
) -> Any:  # noqa: ANN401
    if not isinstance(payload, dict) or "__hatchet_encrypted_payload" not in payload:
        return payload

    if payload_encryptor is None:
        raise PayloadDecryptionError(
            "Received an encrypted payload, but no `payload_encryptor` is set on the client config."
        )

    envelope = EncryptedPayloadEnvelope.model_validate(payload)

    return json.loads(payload_encryptor.decrypt(envelope))


def validate_payload(
    validator: TypeAdapter[TPayload],
    payload: Any,  # noqa: ANN401
    hide_input_values_in_errors: bool,
) -> TPayload:
    try:
        return validator.validate_python(payload, context=HATCHET_PYDANTIC_SENTINEL)
    except ValidationError as e:
        if hide_input_values_in_errors:
            ## `str(e)` contains `input_value=<the decrypted payload>`, and the worker sends the message
            ## and traceback of a task's error to the engine in plain text. This raises the same error
            ## without the input values, and `from None` keeps `e` out of the traceback.
            raise ValidationError.from_exception_data(
                e.title,
                cast("list[InitErrorDetails]", e.errors()),
                hide_input=True,
            ) from None

        raise
