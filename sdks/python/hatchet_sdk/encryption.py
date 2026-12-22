import json
import os
import threading
import time
from abc import ABC, abstractmethod
from base64 import b64decode, b64encode
from collections import OrderedDict
from datetime import timedelta
from importlib.util import find_spec
from typing import Any, Literal, NamedTuple, TypeGuard, TypeVar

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
AES_256_KEY_LENGTH_BYTES = 32
MAX_CACHED_UNWRAPPED_DATA_KEYS = 1000
MAX_CACHED_CURRENT_DATA_KEYS = 1000


class DataKey(BaseModel):
    key_id: str
    plaintext: bytes = Field(
        repr=False,
        min_length=AES_256_KEY_LENGTH_BYTES,
        max_length=AES_256_KEY_LENGTH_BYTES,
    )
    wrapped: bytes


ENCRYPTED_PAYLOAD_KEY = "__hatchet_encrypted_payload"
SERIALIZED_ENCRYPTED_PAYLOAD_PREFIX = f'{{"{ENCRYPTED_PAYLOAD_KEY}":'


class EncryptedPayload(BaseModel):
    ## `wrapped_dek`, `nonce`, and `ct` are standard base64, which is how the proto JSON mapping writes bytes,
    ## so that this can become a proto message without changing payloads that are already stored.
    v: Literal[1] = 1
    alg: Literal["AES-256-GCM"] = "AES-256-GCM"
    kid: str
    wrapped_dek: str
    nonce: str
    ct: str


class UnwrappedDataKey(NamedTuple):
    plaintext: bytes
    unwrapped_at_monotonic: float


class CurrentDataKey:
    def __init__(self) -> None:
        self.lock = threading.Lock()
        self.data_key: DataKey | None = None
        self.created_at_monotonic = 0.0
        self.last_generation_attempt_at_monotonic = 0.0


class KeyProvider(ABC):
    """
    Wraps and unwraps data keys with a key the customer controls (e.g. a KMS key).
    All of its methods are called synchronously, including on the worker's event loop, so give the KMS client a short timeout.

    Rotating the wrapping key: every encrypted payload stores the `key_id` of the wrapping key its data key was wrapped with,
    and Hatchet never re-encrypts a stored payload. To rotate, return the new wrapping key's id from `generate_data_key`
    and keep unwrapping with whichever key `unwrap_data_key` is asked for.

    - Deploy the ability to unwrap with the new key to every process that reads payloads (workers and clients that
      wait for run results) before any process starts wrapping with it.
    - Keep an old wrapping key usable for as long as Hatchet retains payloads encrypted under it.
      A payload whose wrapping key is deleted can never be decrypted.
    - A process keeps data keys in memory for up to the encryptor's `data_key_max_age`, so a running process can
      keep encrypting and decrypting for that long after a wrapping key is disabled.
    """

    def get_key_name(self, input: dict[str, Any]) -> str:  # noqa: ARG002
        """
        Choose which key encrypts a run, e.g. the id of the customer the run belongs to. Every run uses the same key by default.

        Called with the input when a run is triggered, and again on the worker to encrypt the outputs of the run's tasks,
        so it must always return the same name for the same input. Called with the payload when an encrypted event is pushed.
        Raise if the input does not identify a key: the run is then not triggered, or its task fails before it starts.

        :param input: The run's input or the event's payload, as decoded from JSON.

        :return: The name that is passed to `generate_data_key`. It is not sent to Hatchet.
        """
        return "default"

    @abstractmethod
    def generate_data_key(self, key_name: str) -> DataKey:
        """
        Generate a new data key and wrap it with the current wrapping key for `key_name`.

        :param key_name: The name that `get_key_name` returned.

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

    Each process generates one data key per key name (see `KeyProvider.get_key_name`) and reuses it for encryption. The first encryption
    after the key is `data_key_refresh_interval` old generates a new one. If the key provider fails then, the process
    logs the error and keeps the key it has for another `data_key_refresh_interval`, until the key is `data_key_max_age` old.
    After that, or when it has no key yet, it raises.

    Only the inputs of runs triggered through a workflow or task object declared with `encrypt_payloads=True` and their task outputs
    are encrypted. Inputs sent any other way (`runs.create`, `crons.create`,
    `scheduled.create`, events, the dashboard) are sent in plain text, and the worker runs them with a warning.
    Logs, streams, additional metadata, event and filter payloads, and the messages and tracebacks of errors raised
    by your tasks are also sent in plain text.

    Set `payload_encryptor` on every worker and client that reads payloads before any workflow sets `encrypt_payloads=True`,
    because a process without one fails every encrypted payload it receives.
    Payloads are only decrypted where a task reads them and where a client waits for a run's result (e.g. `run`, `ref.result()`).
    Everything else that fetches runs, events, crons, or scheduled runs (e.g. `runs.get`, `runs.get_result`, `events.list`)
    returns the encrypted form as stored.
    A worker only decrypts inputs, parent outputs, and event payloads in tasks of workflows that set `encrypt_payloads=True`,
    so that the engine cannot get a decrypted value back in a plain text output by sending a ciphertext to another workflow.
    A task of any other workflow fails if one of those is encrypted. Any task can read the result of a child it spawned.

    Decrypting costs one key provider call per data key the process has not unwrapped in the last `data_key_max_age`.

    :param key_provider: The provider that generates and unwraps data keys, e.g. with the customer's KMS.
    :param data_key_refresh_interval: How long to use a data key for encryption before generating a new one.
    :param data_key_max_age: How long a data key can be used, for encryption or decryption, without the key provider generating or
        unwrapping it again. This is how long a running process can keep using a wrapping key after access to it is revoked.
        Zero calls the key provider for every payload.

    :raises ImportError: If the `encryption` extra is not installed.
    """

    def __init__(
        self,
        key_provider: KeyProvider,
        data_key_refresh_interval: timedelta = timedelta(hours=1),
        data_key_max_age: timedelta = timedelta(hours=2),
    ) -> None:
        if find_spec("cryptography") is None:
            raise ImportError(
                'Payload encryption requires the `encryption` extra: pip install "hatchet-sdk[encryption]"'
            )

        self._key_provider = key_provider
        self._data_key_refresh_interval_seconds = (
            data_key_refresh_interval.total_seconds()
        )
        self._data_key_max_age_seconds = data_key_max_age.total_seconds()

        self._current_data_keys_lock = threading.Lock()
        self._current_data_keys_by_key_name: OrderedDict[str, CurrentDataKey] = (
            OrderedDict()
        )

        self._unwrapped_data_keys_lock = threading.Lock()
        self._unwrapped_data_keys: OrderedDict[tuple[str, bytes], UnwrappedDataKey] = (
            OrderedDict()
        )

    def get_key_name(self, input: dict[str, Any]) -> str:
        key_name = self._key_provider.get_key_name(input)

        if not isinstance(
            key_name, str
        ):  # pyright: ignore[reportUnnecessaryIsInstance]
            raise TypeError(
                f"`get_key_name` must return a string, but it returned a value of type {type(key_name).__name__}"
            )

        return key_name

    def encrypt_input(self, serialized_input: bytes) -> dict[str, Any]:
        return self.encrypt(
            serialized_input, self.get_key_name(json.loads(serialized_input))
        )

    def encrypt(self, serialized_payload: bytes, key_name: str) -> dict[str, Any]:
        from cryptography.hazmat.primitives.ciphers.aead import AESGCM

        data_key = self._get_current_data_key(key_name)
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

    def _get_current_data_key(self, key_name: str) -> DataKey:
        with self._current_data_keys_lock:
            current = self._current_data_keys_by_key_name.setdefault(
                key_name, CurrentDataKey()
            )
            self._current_data_keys_by_key_name.move_to_end(key_name)

            if len(self._current_data_keys_by_key_name) > MAX_CACHED_CURRENT_DATA_KEYS:
                self._current_data_keys_by_key_name.popitem(last=False)

        with current.lock:
            now = time.monotonic()
            usable_data_key = (
                current.data_key
                if now - current.created_at_monotonic < self._data_key_max_age_seconds
                else None
            )

            if (
                usable_data_key is not None
                and now - current.last_generation_attempt_at_monotonic
                < self._data_key_refresh_interval_seconds
            ):
                return usable_data_key

            current.last_generation_attempt_at_monotonic = now

            try:
                data_key = self._key_provider.generate_data_key(key_name)
            except Exception:
                if usable_data_key is None:
                    raise

                logger.exception(
                    "failed to generate a new data key, so the current one stays in use until the next attempt or until it reaches its maximum age"
                )

                return usable_data_key

            current.data_key = data_key
            current.created_at_monotonic = now

            return data_key

    def _unwrap_data_key(self, key_id: str, wrapped: bytes) -> bytes:
        cache_key = (key_id, wrapped)
        now = time.monotonic()

        with self._unwrapped_data_keys_lock:
            cached = self._unwrapped_data_keys.get(cache_key)

            if (
                cached is not None
                and now - cached.unwrapped_at_monotonic < self._data_key_max_age_seconds
            ):
                self._unwrapped_data_keys.move_to_end(cache_key)
                return cached.plaintext

        plaintext = self._key_provider.unwrap_data_key(key_id, wrapped)

        with self._unwrapped_data_keys_lock:
            self._unwrapped_data_keys[cache_key] = UnwrappedDataKey(plaintext, now)
            self._unwrapped_data_keys.move_to_end(cache_key)

            if len(self._unwrapped_data_keys) > MAX_CACHED_UNWRAPPED_DATA_KEYS:
                self._unwrapped_data_keys.popitem(last=False)

        return plaintext


def is_encrypted_payload(payload: JsonValue) -> TypeGuard[dict[str, Any]]:
    return isinstance(payload, dict) and ENCRYPTED_PAYLOAD_KEY in payload


def decrypt_payload_if_encrypted(
    payload: JsonValue,
    payload_encryptor: PayloadEncryptor | None,
) -> Any:  # noqa: ANN401
    if not is_encrypted_payload(payload):
        return payload

    if payload_encryptor is None:
        raise PayloadDecryptionError(
            "Received an encrypted payload, but no `payload_encryptor` is set on the client config, "
            "or the task reading it belongs to a workflow that does not set `encrypt_payloads=True`."
        )

    encrypted_payload = EncryptedPayload.model_validate(payload[ENCRYPTED_PAYLOAD_KEY])

    return json.loads(payload_encryptor.decrypt(encrypted_payload))


def decrypt_run_output(
    output: JsonValue,
    payload_encryptor: PayloadEncryptor | None,
) -> dict[str, Any]:
    ## The output of a standalone task's run is the task's output, and the output of a DAG's run is keyed by task name.
    decrypted_output = decrypt_payload_if_encrypted(output, payload_encryptor)

    return {
        key: decrypt_payload_if_encrypted(value, payload_encryptor)
        for key, value in decrypted_output.items()
    }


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
