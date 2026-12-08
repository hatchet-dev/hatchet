import json
import os
import threading
import time
from abc import ABC, abstractmethod
from base64 import b64decode, b64encode
from collections import OrderedDict
from datetime import timedelta
from importlib.util import find_spec
from typing import Any, Literal, TypeGuard, TypeVar

from pydantic import (
    BaseModel,
    Field,
    JsonValue,
    TypeAdapter,
    ValidationError,
)

from hatchet_sdk.exceptions import PayloadDecryptionError
from hatchet_sdk.logger import logger
from hatchet_sdk.serde import HATCHET_PYDANTIC_SENTINEL

TPayload = TypeVar("TPayload")

AES_GCM_NONCE_LENGTH_BYTES = 12
MAX_CACHED_UNWRAPPED_DATA_KEYS = 1000


class DataKey(BaseModel):
    key_id: str
    plaintext: bytes = Field(repr=False)
    wrapped: bytes


ENCRYPTED_PAYLOAD_KEY = "__hatchet_encrypted_payload"


class EncryptedPayload(BaseModel):
    ## `wrapped_dek`, `nonce`, and `ct` are standard base64, which is how the proto JSON mapping writes bytes,
    ## so that this can become a proto message without changing payloads that are already stored.
    v: Literal[1] = 1
    alg: Literal["AES-256-GCM"] = "AES-256-GCM"
    kid: str
    wrapped_dek: str
    nonce: str
    ct: str


class KeyProvider(ABC):
    """
    Wraps and unwraps data keys with a key the customer controls (e.g. a KMS key).
    Implementations must be picklable, because the client config is copied into the worker's action listener process.
    Both methods are called synchronously, including on the worker's event loop, so give the KMS client a short timeout.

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
    after the key is `data_key_refresh_interval` old generates a new one. If the key provider fails then, the process
    logs the error and keeps the key it has for another `data_key_refresh_interval`. It only raises when it has no key yet.

    Only the inputs and task outputs of runs triggered through this SDK are encrypted. Logs, streams, additional metadata,
    event and filter payloads, and the messages and tracebacks of errors raised by your tasks are sent in plain text.

    Set `payload_encryptor` on every worker and client that reads payloads before any workflow sets `encrypt_payloads=True`,
    because a process without one fails every encrypted payload it receives.

    Decrypting costs one key provider call per data key the process has not seen before
    (i.e. roughly one per producing process per `data_key_refresh_interval`).

    :param key_provider: The provider that generates and unwraps data keys, e.g. with the customer's KMS.
    :param data_key_refresh_interval: How long to use a data key for encryption before generating a new one.

    :raises ImportError: If the `encryption` extra is not installed.
    """

    def __init__(
        self,
        key_provider: KeyProvider,
        data_key_refresh_interval: timedelta = timedelta(hours=1),
    ) -> None:
        if find_spec("cryptography") is None:
            raise ImportError(
                'Payload encryption requires the `encryption` extra: pip install "hatchet-sdk[encryption]"'
            )

        self._key_provider = key_provider
        self._data_key_refresh_interval = data_key_refresh_interval

        self._current_data_key_lock = threading.Lock()
        self._current_data_key: DataKey | None = None
        self._current_data_key_created_at_monotonic = 0.0

        self._unwrapped_data_keys_lock = threading.Lock()
        self._unwrapped_data_keys_by_wrapped_key: OrderedDict[bytes, bytes] = (
            OrderedDict()
        )

    def __reduce__(
        self,
    ) -> tuple[type["PayloadEncryptor"], tuple[KeyProvider, timedelta]]:
        return (
            PayloadEncryptor,
            (self._key_provider, self._data_key_refresh_interval),
        )

    def encrypt(self, serialized_payload: bytes) -> dict[str, Any]:
        from cryptography.hazmat.primitives.ciphers.aead import AESGCM

        data_key = self._get_current_data_key()
        nonce = os.urandom(AES_GCM_NONCE_LENGTH_BYTES)

        return {
            ENCRYPTED_PAYLOAD_KEY: EncryptedPayload(
                kid=data_key.key_id,
                wrapped_dek=b64encode(data_key.wrapped).decode("ascii"),
                nonce=b64encode(nonce).decode("ascii"),
                ct=b64encode(
                    AESGCM(data_key.plaintext).encrypt(nonce, serialized_payload, None)
                ).decode("ascii"),
            ).model_dump()
        }

    def decrypt(self, encrypted_payload: EncryptedPayload) -> bytes:
        from cryptography.hazmat.primitives.ciphers.aead import AESGCM

        data_key_plaintext = self._unwrap_data_key(
            encrypted_payload.kid, b64decode(encrypted_payload.wrapped_dek)
        )

        return AESGCM(data_key_plaintext).decrypt(
            b64decode(encrypted_payload.nonce),
            b64decode(encrypted_payload.ct),
            None,
        )

    def _get_current_data_key(self) -> DataKey:
        with self._current_data_key_lock:
            if (
                self._current_data_key is None
                or time.monotonic() - self._current_data_key_created_at_monotonic
                >= self._data_key_refresh_interval.total_seconds()
            ):
                try:
                    data_key = self._key_provider.generate_data_key()
                except Exception:
                    if self._current_data_key is None:
                        raise

                    logger.exception(
                        "failed to generate a new data key, so the current one stays in use for another refresh interval"
                    )
                    self._current_data_key_created_at_monotonic = time.monotonic()

                    return self._current_data_key

                self._current_data_key = data_key
                self._current_data_key_created_at_monotonic = time.monotonic()
                self._cache_unwrapped_data_key(data_key.wrapped, data_key.plaintext)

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
                > MAX_CACHED_UNWRAPPED_DATA_KEYS
            ):
                self._unwrapped_data_keys_by_wrapped_key.popitem(last=False)


def _is_encrypted_payload(payload: JsonValue) -> TypeGuard[dict[str, Any]]:
    return isinstance(payload, dict) and ENCRYPTED_PAYLOAD_KEY in payload


def decrypt_payload_if_encrypted(
    payload: JsonValue,
    payload_encryptor: PayloadEncryptor | None,
) -> Any:  # noqa: ANN401
    if not _is_encrypted_payload(payload):
        return payload

    if payload_encryptor is None:
        raise PayloadDecryptionError(
            "Received an encrypted payload, but no `payload_encryptor` is set on the client config."
        )

    encrypted_payload = EncryptedPayload.model_validate(payload[ENCRYPTED_PAYLOAD_KEY])

    return json.loads(payload_encryptor.decrypt(encrypted_payload))


def decrypt_nested_payloads_or_omit_without_encryptor(
    value: JsonValue,
    payload_encryptor: PayloadEncryptor | None,
) -> Any:  # noqa: ANN401
    """
    For run details, which are also read by clients that only need a run's status or metadata.
    Every encrypted payload nested in `value` is replaced by its plain text, or by `None` if there is no `payload_encryptor`.
    """
    if _is_encrypted_payload(value):
        if payload_encryptor is None:
            return None

        return decrypt_payload_if_encrypted(value, payload_encryptor)

    if isinstance(value, dict):
        return {
            key: decrypt_nested_payloads_or_omit_without_encryptor(
                nested, payload_encryptor
            )
            for key, nested in value.items()
        }

    if isinstance(value, list):
        return [
            decrypt_nested_payloads_or_omit_without_encryptor(nested, payload_encryptor)
            for nested in value
        ]

    return value


def validate_payload(
    validator: TypeAdapter[TPayload],
    payload: Any,  # noqa: ANN401
    hide_input_values_in_errors: bool,
) -> TPayload:
    try:
        return validator.validate_python(payload, context=HATCHET_PYDANTIC_SENTINEL)
    except ValidationError as e:
        if hide_input_values_in_errors:
            ## The worker sends the message and traceback of a task's error to the engine in plain text, and
            ## a pydantic error carries the decrypted payload in its input values, its messages (discriminator
            ## tags, custom validators) and its locations (dict keys). Only the error types are reported,
            ## and `from None` keeps `e` out of the traceback.
            error_types = ", ".join(
                error["type"]
                for error in e.errors(
                    include_url=False, include_context=False, include_input=False
                )
            )

            raise ValueError(
                f"{e.error_count()} validation error(s) for {e.title}: {error_types}. "
                "Locations, messages, and values are omitted because the payload is encrypted."
            ) from None

        raise
