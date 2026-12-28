from __future__ import annotations

import asyncio
import hashlib
import json
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta
from functools import partial
from typing import TYPE_CHECKING, Any, Generic, ParamSpec, TypeVar, cast, overload

from pydantic import BaseModel, TypeAdapter
from typing_extensions import deprecated

from hatchet_sdk.clients.listeners.durable_event_listener import (
    DurableEventListener,
    DurableTaskEventLogEntryResult,
    DurableTaskEventMemoAck,
    DurableTaskEventRunAck,
    DurableTaskEventWaitForAck,
    MemoEvent,
    RunChildEvent,
    RunChildrenEvent,
    WaitForEvent,
)
from hatchet_sdk.conditions import (
    Condition,
    OrGroup,
    SleepCondition,
    UserEventCondition,
    build_conditions_proto,
    flatten_conditions,
    raise_for_duplicate_readable_data_keys,
    task_of_task_or_standalone,
)
from hatchet_sdk.contracts.dispatcher_pb2 import STEP_EVENT_TYPE_CANCELLED
from hatchet_sdk.encryption import (
    SERIALIZED_ENCRYPTED_PAYLOAD_PREFIX,
    PayloadEncryptor,
    decrypt_payload_if_encrypted,
    decrypt_run_output,
    validate_payload,
)
from hatchet_sdk.exceptions import (
    CancelledRunError,
    FailedTaskRunExceptionGroup,
    NonRetryableError,
    TaskRunError,
)
from hatchet_sdk.logger import logger
from hatchet_sdk.runnables.action import BatchEventItem
from hatchet_sdk.runnables.types import (
    R,
    TWorkflowInput,
    ValidTaskReturnType,
)
from hatchet_sdk.serde import HATCHET_PYDANTIC_SENTINEL
from hatchet_sdk.types.priority import Priority, priority_from_int
from hatchet_sdk.utils.timedelta_to_expression import (
    expr_to_timedelta,
    timedelta_to_expr,
)
from hatchet_sdk.utils.typing import (
    DataclassInstance,
    JSONSerializableMapping,
    LogLevel,
)
from hatchet_sdk.worker.durable_eviction.instrumentation import (
    aio_durable_eviction_wait,
)
from hatchet_sdk.worker.runner.utils.capture_logs import AsyncLogSender, LogRecord

PMemo = ParamSpec("PMemo")
TMemo = TypeVar("TMemo", bound=ValidTaskReturnType)

TEvent = TypeVar("TEvent")

if TYPE_CHECKING:
    from collections.abc import Awaitable, Callable

    from hatchet_sdk.clients.admin import (
        AdminClient,
        WorkflowRunTriggerConfig,
    )
    from hatchet_sdk.clients.dispatcher.dispatcher import (  # type: ignore[attr-defined]
        Action,
        DispatcherClient,
    )
    from hatchet_sdk.features.events import EventClient
    from hatchet_sdk.features.runs import RunsClient
    from hatchet_sdk.runnables.task import Task
    from hatchet_sdk.runnables.workflow import Standalone
    from hatchet_sdk.types.labels import WorkerLabel
    from hatchet_sdk.worker.durable_eviction.manager import DurableEvictionManager
    from hatchet_sdk.workflow_run import WorkflowRunRef


TPayload = TypeVar("TPayload", bound=BaseModel | DataclassInstance | dict[str, Any])


class SleepResult(BaseModel):
    duration: timedelta


class EventWaitResult(BaseModel, Generic[TEvent]):
    key: str
    payload: TEvent


class MemoNowResult(BaseModel):
    ts: datetime


class OrGroupResult(BaseModel):
    result: SleepResult | EventWaitResult[Any] | OrGroupResult


OrGroupResult.model_rebuild()


def _merge_worker_labels(
    existing_labels: list[WorkerLabel], upserted_labels: list[WorkerLabel]
) -> list[WorkerLabel]:
    upserted_keys = {label.key for label in upserted_labels}

    return [
        label for label in existing_labels if label.key not in upserted_keys
    ] + upserted_labels


@dataclass
class _ConditionMeta:
    key_to_condition: dict[str, Condition]
    or_group_ids: set[str]


def _build_condition_meta(
    conditions: list[Condition | OrGroup], flat_conditions: list[Condition]
) -> _ConditionMeta:
    return _ConditionMeta(
        key_to_condition={c._base.readable_data_key: c for c in flat_conditions},
        or_group_ids={c.or_group_id for c in conditions if isinstance(c, OrGroup)},
    )


def _parse_single_result(
    key: str,
    condition: Condition,
    match_data: dict[str, Any],
    payload_encryptor: PayloadEncryptor | None,
) -> SleepResult | EventWaitResult[Any]:
    if isinstance(condition, SleepCondition):
        return SleepResult(
            duration=expr_to_timedelta(match_data.get("sleep_duration", ""))
        )
    return EventWaitResult(
        key=key, payload=decrypt_payload_if_encrypted(match_data, payload_encryptor)
    )


def _parse_wait_for_payload(
    payload: dict[str, Any],
    meta: _ConditionMeta,
    payload_encryptor: PayloadEncryptor | None,
) -> list[SleepResult | EventWaitResult[Any] | OrGroupResult]:
    results: list[SleepResult | EventWaitResult[Any] | OrGroupResult] = []
    seen_or_groups: set[str] = set()

    for key, matches in payload.get("CREATE", {}).items():
        condition = meta.key_to_condition.get(key)
        if condition is None:
            continue

        for match_data in matches:
            inner = _parse_single_result(key, condition, match_data, payload_encryptor)
            group_id = condition._base.or_group_id

            if group_id in meta.or_group_ids:
                if group_id not in seen_or_groups:
                    seen_or_groups.add(group_id)
                    results.append(OrGroupResult(result=inner))
            else:
                results.append(inner)

    return results


def _compute_memo_key(
    task_run_external_id: str,
    *args: Any,  # noqa: ANN401
    **kwargs: Any,  # noqa: ANN401
) -> bytes:
    h = hashlib.sha256()
    h.update(task_run_external_id.encode())
    h.update(json.dumps(args, default=str, sort_keys=True).encode())
    h.update(json.dumps(kwargs, default=str, sort_keys=True).encode())
    return h.digest()


class Context:
    def __init__(
        self,
        action: Action,
        dispatcher_client: DispatcherClient,
        admin_client: AdminClient,
        event_client: EventClient,
        durable_event_listener: DurableEventListener | None,
        runs_client: RunsClient,
        lifespan_context: Any | None,  # noqa: ANN401
        log_sender: AsyncLogSender,
        max_attempts: int,
        task_name: str,
        workflow_name: str,
        worker_labels: list[WorkerLabel],
        payload_encryptor: PayloadEncryptor | None,
    ) -> None:

        self._data = action.action_payload

        self._action = action

        self._task_run_external_id = action.task_run_external_id
        self._exit_flag = False
        self._dispatcher_client = dispatcher_client
        self._admin_client = admin_client
        self._event_client = event_client
        self._runs_client = runs_client
        self._durable_event_listener = durable_event_listener

        self._input = self._data.input
        self._filter_payload = self._data.filter_payload
        self._log_sender = log_sender

        self._lifespan_context = lifespan_context

        self._stream_index = 0
        self._max_attempts = max_attempts
        self._workflow_name = workflow_name
        self._task_name = task_name
        self._worker_labels = worker_labels
        self._payload_encryptor = payload_encryptor
        self._output_key_name: str | None = None
        self._on_slot_released: Callable[[], object] = lambda: None

    @property
    def worker_id(self) -> str:
        return self._action.worker_id

    @property
    def worker_labels(self) -> list[WorkerLabel]:
        return list(self._worker_labels)

    def upsert_worker_labels(self, labels: list[WorkerLabel]) -> None:
        self._dispatcher_client.upsert_worker_labels(self.worker_id, labels)
        self._worker_labels = _merge_worker_labels(self._worker_labels, labels)

    async def aio_upsert_worker_labels(self, labels: list[WorkerLabel]) -> None:
        await self._dispatcher_client.async_upsert_worker_labels(self.worker_id, labels)
        self._worker_labels = _merge_worker_labels(self._worker_labels, labels)

    @property
    def filter_payload(self) -> JSONSerializableMapping:
        return self._filter_payload

    def _increment_stream_index(self) -> int:
        index = self._stream_index
        self._stream_index += 1

        return index

    def was_skipped(
        self, task: Task[TWorkflowInput, R] | Standalone[TWorkflowInput, R]
    ) -> bool:
        """
        Check if a given task was skipped. You can read about skipping in [the docs](https://docs.hatchet.run/v1/directed-acyclic-graphs#checking-if-a-parent-was-skipped).

        :param task: The task to check the status of (skipped or not). A standalone task refers to its task in a dynamic DAG.
        :return: True if the task was skipped, False otherwise.
        """
        task = task_of_task_or_standalone(task)

        return self._data.parents.get(task.name, {}).get("skipped", False) is True

    def task_output(
        self, task: Task[TWorkflowInput, R] | Standalone[TWorkflowInput, R]
    ) -> R:
        """
        Get the output of a parent task in a DAG.

        :param task: The task whose output you want to retrieve. A standalone task refers to its task in a dynamic DAG.
        :return: The output of the parent task, validated against the task's validators.
        :raises ValueError: If the task was skipped or if the task output for the task is not found.
        """

        task = task_of_task_or_standalone(task)

        if self.was_skipped(task):
            raise ValueError(f"{task.name} was skipped")

        try:
            parent_task_output = self._data.parents[task.name]
        except KeyError as e:
            raise ValueError(f"Task output for '{task.name}' not found") from e

        return cast(
            "R",
            validate_payload(
                task._validators.task_output,
                decrypt_payload_if_encrypted(
                    parent_task_output, self._payload_encryptor
                ),
                hide_input_values_in_errors=task._workflow._config.encrypt_payloads,
            ),
        )

    @property
    def was_triggered_by_event(self) -> bool:
        """
        A property that indicates whether the workflow was triggered by an event.

        :return: True if the workflow was triggered by an event, False otherwise.
        """
        if self._action.triggering_event_external_id is not None:
            return True

        return self._data.triggered_by == "event"

    @property
    def _workflow_input(self) -> JSONSerializableMapping:
        """
        The input to the workflow, as a dictionary. It's recommended to use the `input` parameter to the task (the first argument passed into the task at runtime) instead of this property.

        :return: The input to the workflow.
        """

        return self._input

    @property
    def lifespan(self) -> Any:  # noqa: ANN401
        """
        The worker lifespan, if it exists. You can read about lifespans in [the docs](https://docs.hatchet.run/reference/python/lifespans).

        **Note: You'll need to cast the return type of this property to the type returned by your lifespan generator.**
        """
        return self._lifespan_context

    @property
    def workflow_run_id(self) -> str:
        """
        The id of the current workflow run.

        :return: The id of the current workflow run.
        """
        return self._action.workflow_run_id

    @property
    def task_run_id(self) -> str:
        """
        The id of the current task run.

        :return: The id of the current task run.
        """
        return self._action.task_run_external_id

    def _set_cancellation_flag(self) -> None:
        self._exit_flag = True

    def cancel(self) -> None:
        """
        Cancel the current task run. This will call the Hatchet API to cancel the task run and set the exit flag to True.

        :return: None
        """
        logger.debug("cancelling task...")
        if self._action.batch_items:
            self._dispatcher_client.send_batch_action_event(
                self._action,
                STEP_EVENT_TYPE_CANCELLED,
                [
                    BatchEventItem(task_run_external_id=ext_id)
                    for ext_id in self._action.batch_items
                ],
            )
        else:
            self._runs_client.cancel(self._task_run_external_id)
        self._set_cancellation_flag()

    async def aio_cancel(self) -> None:
        """
        Cancel the current task run. This will call the Hatchet API to cancel the task run and set the exit flag to True.

        :return: None
        """
        logger.debug("cancelling task...")
        if self._action.batch_items:
            await self._dispatcher_client._try_aio_send_batch_action_event(
                self._action,
                STEP_EVENT_TYPE_CANCELLED,
                [
                    BatchEventItem(task_run_external_id=ext_id)
                    for ext_id in self._action.batch_items
                ],
            )
        else:
            await self._runs_client.aio_cancel(self._task_run_external_id)
        self._set_cancellation_flag()

    @property
    def is_cancelled(self) -> bool:
        """
        Check if the current task run has been cancelled.

        :return: True if the task run has been cancelled, False otherwise.
        """
        return self._exit_flag

    def log(self, line: str | JSONSerializableMapping) -> None:
        """
        Log a line to the Hatchet API. This will send the log line to the Hatchet API and return immediately.

        :param line: The line to log. Can be a string or a JSON serializable mapping.
        :return: None
        """

        if self._task_run_external_id == "":
            return

        if not isinstance(line, str):
            try:
                line = json.dumps(line)
            except Exception:
                line = str(line)

        logger.info(line)
        self._log_sender.publish(
            LogRecord(
                message=line,
                task_run_external_id=self._task_run_external_id,
                level=LogLevel.INFO,
                task_retry_count=self.retry_count,
            )
        )

    async def aio_log(self, line: str | JSONSerializableMapping) -> None:
        """
        Log a line to the Hatchet API. This will send the log line to the Hatchet API and return immediately.

        :param line: The line to log. Can be a string or a JSON serializable mapping.
        :return: None
        """

        await asyncio.to_thread(self.log, line)

    def release_slot(self) -> None:
        """
        Manually release the slot for the current task run to free up a slot on the worker. Note that this is an advanced feature and should be used with caution.

        :return: None
        """
        self._dispatcher_client.release_slot(self._task_run_external_id)
        self._on_slot_released()

    async def aio_release_slot(self) -> None:
        """
        Manually release the slot for the current task run to free up a slot on the worker. Note that this is an advanced feature and should be used with caution.

        :return: None
        """
        await self._dispatcher_client.aio_release_slot(self.task_run_id)
        self._on_slot_released()

    @deprecated(
        "`ctx.put_stream` is deprecated. Use `hatchet.streams.aio_publish` instead."
    )
    def put_stream(self, data: str | bytes) -> None:
        """
        Put a stream event to the Hatchet API. This will send the data to the Hatchet API and return immediately. You can then subscribe to the stream from a separate consumer.

        :param data: The data to send to the Hatchet API. Can be a string or bytes.
        :return: None
        """
        self._event_client._stream(
            data=data,
            task_run_external_id=self._task_run_external_id,
            index=self._increment_stream_index(),
        )

    @deprecated(
        "`ctx.aio_put_stream` is deprecated. Use `hatchet.streams.aio_publish` instead."
    )
    async def aio_put_stream(self, data: str | bytes) -> None:
        """
        Put a stream event to the Hatchet API. This will send the data to the Hatchet API and return immediately. You can then subscribe to the stream from a separate consumer.

        :param data: The data to send to the Hatchet API. Can be a string or bytes.
        :return: None
        """
        await self._event_client._aio_stream(
            data=data,
            task_run_external_id=self._task_run_external_id,
            index=self._increment_stream_index(),
        )

    def refresh_timeout(self, increment_by: timedelta) -> None:
        """
        Refresh the timeout for the current task run. You can read about refreshing timeouts in [the docs](https://docs.hatchet.run/v1/timeouts#refreshing-timeouts).

        :param increment_by: The amount of time to increment the timeout by.
        :return: None
        """

        self._dispatcher_client.refresh_timeout(
            task_run_external_id=self._task_run_external_id,
            increment_by=timedelta_to_expr(increment_by),
        )

    async def aio_refresh_timeout(self, increment_by: timedelta) -> None:
        """
        Refresh the timeout for the current task run. You can read about refreshing timeouts in [the docs](https://docs.hatchet.run/v1/timeouts#refreshing-timeouts).

        :param increment_by: The amount of time to increment the timeout by.
        :return: None
        """

        await asyncio.to_thread(self.refresh_timeout, increment_by)

    @property
    def retry_count(self) -> int:
        """
        The retry count of the current task run, which corresponds to the number of times the task has been retried.

        :return: The retry count of the current task run.
        """
        return self._action.retry_count

    @property
    def attempt_number(self) -> int:
        """
        The attempt number of the current task run, which corresponds to the number of times the task has been attempted, including the initial attempt. This is one more than the retry count.

        :return: The attempt number of the current task run.
        """

        return self.retry_count + 1

    @property
    def max_attempts(self) -> int:
        """
        The maximum number of attempts allowed for the current task run, computed as the number of retries plus one.

        :return: The maximum number of attempts allowed for the current task run.
        """

        return self._max_attempts

    @property
    def additional_metadata(self) -> JSONSerializableMapping:
        """
        The additional metadata sent with the current task run.

        :return: The additional metadata sent with the current task run, or None if no additional metadata was sent.
        """
        return self._action.additional_metadata

    @property
    def child_index(self) -> int | None:
        return self._action.child_workflow_index

    @property
    def child_key(self) -> str | None:
        return self._action.child_workflow_key

    @property
    def parent_workflow_run_id(self) -> str | None:
        """
        The parent workflow run id of the current task run, if it exists. This is useful for knowing which workflow run spawned this run as a child.

        :return: The parent workflow run id of the current task run, or None if it does not exist.
        """
        return self._action.parent_workflow_run_id

    @property
    def priority(self) -> Priority | None:
        """
        The priority that the current task was run with.

        :return: The priority of the current task run, or None if no priority was set.
        """
        raw_priority = self._action.priority

        if raw_priority is None:
            return None

        try:
            return priority_from_int(raw_priority)
        except ValueError:
            return None

    @property
    def workflow_id(self) -> str | None:
        """
        The id of the workflow that this task belongs to.

        :return: The id of the workflow that this task belongs to.
        """

        return self._action.workflow_id

    @property
    def workflow_version_id(self) -> str | None:
        """
        The id of the workflow version that this task belongs to.

        :return: The id of the workflow version that this task belongs to.
        """

        return self._action.workflow_version_id

    @property
    def task_run_errors(self) -> dict[str, TaskRunError]:
        """
        A helper intended to be used in an on-failure task to retrieve the errors that occurred in upstream task runs.

        :return: A dictionary mapping the name of each failed upstream task to its error. Empty if no upstream task failed.
        """
        return {
            task_name: TaskRunError._deserialize(serialized_error)
            for task_name, serialized_error in self._data.task_run_errors.items()
            if serialized_error
        }

    @property
    def workflow_name(self) -> str:
        return self._workflow_name

    @property
    def task_name(self) -> str:
        return self._task_name

    @property
    def triggering_event_id(self) -> str | None:
        return self._action.triggering_event_external_id

    @property
    def triggering_event_key(self) -> str | None:
        return self._action.triggering_event_key

    def get_task_run_error(
        self,
        task: Task[TWorkflowInput, R],
    ) -> TaskRunError | None:
        """
        A helper intended to be used in an on-failure task to retrieve the error that occurred in a specific upstream task run.

        :param task: The task whose error you want to retrieve.
        :return: The error of the task run, or None if no error occurred.
        """
        return self.task_run_errors.get(task.name)


@dataclass
class DurableSpawnResult:
    node_id: int
    branch_id: int
    workflow_name: str
    workflow_run_external_id: str


class DurableContext(Context):
    def __init__(
        self,
        action: Action,
        dispatcher_client: DispatcherClient,
        admin_client: AdminClient,
        event_client: EventClient,
        durable_event_listener: DurableEventListener | None,
        runs_client: RunsClient,
        lifespan_context: Any | None,  # noqa: ANN401
        log_sender: AsyncLogSender,
        max_attempts: int,
        task_name: str,
        workflow_name: str,
        worker_labels: list[WorkerLabel],
        payload_encryptor: PayloadEncryptor | None,
        durable_eviction_manager: DurableEvictionManager | None = None,
    ) -> None:
        super().__init__(
            action,
            dispatcher_client,
            admin_client,
            event_client,
            durable_event_listener,
            runs_client,
            lifespan_context,
            log_sender,
            max_attempts,
            task_name,
            workflow_name,
            worker_labels,
            payload_encryptor,
        )

        self._wait_index = 0
        self._durable_eviction_manager = durable_eviction_manager
        self._send_event_lock = asyncio.Lock()

    @property
    def _durable_listener(self) -> DurableEventListener:
        if self._durable_event_listener is None:
            raise ValueError("Durable task client is not available")

        return self._durable_event_listener

    def _increment_wait_index(self) -> int:
        index = self._wait_index
        self._wait_index += 1

        return index

    ## IMPORTANT: This method is instrumented by HatchetInstrumentor._wrap_aio_wait_for.
    ## Keep the signature in sync with the instrumentor wrapper.
    async def aio_wait_for(
        self,
        *conditions: SleepCondition | UserEventCondition | OrGroup,
        label: str | None = None,
        signal_key: str | None = None,
    ) -> list[SleepResult | EventWaitResult[Any] | OrGroupResult]:
        """
        Durably wait for either a sleep or an event.

        :param *conditions: The conditions to wait for. Can be a SleepCondition, UserEventCondition, or OrGroup.
        :param label: An optional label to attach to the wait. This is useful for debugging and observability purposes, and will be propagated to the event log on the dashboard.
        :param signal_key: An optional key identifying the wait. If not provided, one is generated from the order of the wait within the task run, which is stable across replays.

        :return: A list with one result for each condition (or or-group) that was satisfied.

        :raises ValueError: If the durable task client is not available, or if two conditions have the same `readable_data_key`.
        :raises TypeError: If the engine responds with an unexpected acknowledgement.
        """
        if self._durable_event_listener is None:
            raise ValueError("Durable task client is not available")

        signal_key = signal_key or f"wait_for-{self._increment_wait_index()}"

        flat_conditions = flatten_conditions(list(conditions))
        raise_for_duplicate_readable_data_keys(flat_conditions)
        meta = _build_condition_meta(list(conditions), flat_conditions)

        listener = self._durable_listener

        await self._ensure_stream_started()

        conditions_proto = build_conditions_proto(
            flat_conditions, self._runs_client.client_config
        )
        async with self._send_event_lock:
            ack = await listener.send_event(
                durable_task_external_id=self._task_run_external_id,
                invocation_count=self.invocation_count,
                event=WaitForEvent(wait_for_conditions=conditions_proto, label=label),
            )

        if not isinstance(ack, DurableTaskEventWaitForAck):
            raise TypeError(f"Expected wait-for ack, got {type(ack).__name__}")

        node_id = ack.node_id
        branch_id = ack.branch_id

        async with aio_durable_eviction_wait(
            wait_kind="wait_for",
            resource_id=signal_key,
            action_key=self._action.key,
            eviction_manager=self._durable_eviction_manager,
        ):
            callback_result = await listener.wait_for_callback(
                durable_task_external_id=self._task_run_external_id,
                node_id=node_id,
                branch_id=branch_id,
                invocation_count=self.invocation_count,
            )

        return _parse_wait_for_payload(
            callback_result.payload or {}, meta, self._payload_encryptor
        )

    async def aio_sleep_for(
        self, duration: timedelta, *, label: str | None = None
    ) -> SleepResult:
        """
        Lightweight wrapper for durable sleep. Allows for shorthand usage of `ctx.aio_wait_for` when specifying a sleep condition.

        For more complicated conditions, use `ctx.aio_wait_for` directly.

        :param duration: The duration to sleep for. Should be a timedelta object.
        :param label: An optional label to attach to the sleep. This is useful for debugging and observability purposes, and will be propagated to the event log on the dashboard.

        :return: A SleepResult object containing the actual duration slept, which may be different from the requested duration in cases of durable eviction and resumption.
        """
        wait_index = self._increment_wait_index()

        res = await self.aio_wait_for(
            SleepCondition(duration=duration),
            label=label,
            signal_key=f"sleep:{timedelta_to_expr(duration)}-{wait_index}",
        )

        sleep_result = next((r for r in res if isinstance(r, SleepResult)), None)
        return sleep_result or SleepResult(duration=duration)

    @overload
    async def aio_wait_for_event(
        self,
        key: str,
        expression: str | None = None,
        *,
        payload_validator: type[TPayload],
        scope: str | None = None,
        lookback_window: timedelta | None = None,
        label: str | None = None,
    ) -> EventWaitResult[TPayload]: ...

    @overload
    async def aio_wait_for_event(
        self,
        key: str,
        expression: str | None = None,
        *,
        payload_validator: None = None,
        scope: str | None = None,
        lookback_window: timedelta | None = None,
        label: str | None = None,
    ) -> EventWaitResult[dict[str, Any]]: ...

    async def aio_wait_for_event(
        self,
        key: str,
        expression: str | None = None,
        *,
        payload_validator: type[Any] | None = None,
        scope: str | None = None,
        lookback_window: timedelta | None = None,
        label: str | None = None,
    ) -> EventWaitResult[Any]:
        """
        Lightweight wrapper for waiting for a user event. Allows for shorthand usage of `ctx.aio_wait_for` when specifying a user event condition.

        For more complicated conditions, use `ctx.aio_wait_for` directly.

        :param key: The event key to wait for.
        :param expression: An optional CEL expression to filter events.
        :param payload_validator: An optional type (e.g. a Pydantic model, dataclass, or TypedDict) to validate the event payload against. If provided, the payload will be validated and returned as an instance of this type.
        :param scope: An optional scope to filter events. If provided, only events with a matching scope will be considered when looking for matches. This is required if `lookback_window` is provided (if you wish to consider events that were pushed before the wait was established as valid).
        :param lookback_window: An optional lookback window to consider when waiting for events. If provided, events that were pushed within this time window before the wait was established will be considered as valid matches. This is useful for avoiding race conditions between event pushes and waits.
        :param label: An optional label to attach to the wait. This is useful for debugging and observability purposes, and will be propagated to the event log on the dashboard.

        :raises ValueError: If only one of `scope` or `lookback_window` is provided without the other.
        :return: The payload of the event, validated against the provided payload_validator if it was given, or as a raw dictionary if no payload_validator was provided.
        """

        if (lookback_window and not scope) or (scope and not lookback_window):
            raise ValueError(
                "Both `lookback_window` and scope must be provided together"
            )

        wait_index = self._increment_wait_index()
        consider_events_since = (
            (await self.aio_now()) - lookback_window if lookback_window else None
        )

        result = await self.aio_wait_for(
            UserEventCondition(
                event_key=key,
                expression=expression,
                scope=scope,
                consider_events_since=consider_events_since,
            ),
            label=label,
            signal_key=f"event:{key}-{wait_index}",
        )

        event_result = next((r for r in result if isinstance(r, EventWaitResult)), None)
        if event_result is None:
            raise ValueError(f"No matching event result found for key '{key}'")

        if payload_validator is not None:
            validated = validate_payload(
                TypeAdapter(payload_validator),
                event_result.payload,
                hide_input_values_in_errors=self._payload_encryptor is not None,
            )
            return EventWaitResult(key=event_result.key, payload=validated)

        return cast("EventWaitResult[dict[str, Any]]", event_result)

    ## IMPORTANT: This method is instrumented by HatchetInstrumentor._wrap_spawn_children_no_wait.
    ## Keep the signature in sync with the instrumentor wrapper.
    async def _spawn_children_no_wait(
        self,
        configs: list[WorkflowRunTriggerConfig],
    ) -> list[DurableSpawnResult]:
        for config in configs:
            ## The engine hashes a durably spawned child's input to detect non-determinism on replay,
            ## and the same input encrypts to different bytes every time.
            if config.input and config.input.startswith(
                SERIALIZED_ENCRYPTED_PAYLOAD_PREFIX
            ):
                raise NonRetryableError(
                    f"`{config.workflow_name}` sets `encrypt_payloads=True`, so a durable task cannot spawn it yet: "
                    "replaying the durable task would fail with a non-determinism error."
                )

        listener = self._durable_listener

        await self._ensure_stream_started()

        async with self._send_event_lock:
            ack = await listener.send_event(
                durable_task_external_id=self._task_run_external_id,
                invocation_count=self.invocation_count,
                event=RunChildrenEvent(
                    children=[
                        RunChildEvent(
                            workflow_name=c.workflow_name,
                            input=c.input,
                            run_workflow_opts=c.options,
                        )
                        for c in configs
                    ]
                ),
            )

        if not isinstance(ack, DurableTaskEventRunAck):
            raise TypeError(f"Expected run ack, got {type(ack).__name__}")

        return [
            DurableSpawnResult(
                node_id=entry.node_id,
                branch_id=entry.branch_id,
                workflow_name=configs[i].workflow_name,
                workflow_run_external_id=entry.workflow_run_external_id,
            )
            for i, entry in enumerate(ack.run_entries)
        ]

    async def _aio_result_for_spawned_child(
        self,
        node_id: int,
        branch_id: int,
        workflow_name: str,
        consumed_callback: asyncio.Future[DurableTaskEventLogEntryResult] | None = None,
    ) -> dict[str, Any]:
        listener = self._durable_listener

        async with aio_durable_eviction_wait(
            wait_kind="spawn_child",
            resource_id=workflow_name,
            action_key=self._action.key,
            eviction_manager=self._durable_eviction_manager,
        ):
            result = await (
                listener.wait_for_consumed_callback(consumed_callback)
                if consumed_callback is not None
                else listener.wait_for_callback(
                    durable_task_external_id=self._task_run_external_id,
                    node_id=node_id,
                    branch_id=branch_id,
                    invocation_count=self.invocation_count,
                )
            )

        if result.is_failure:
            raise TaskRunError._deserialize(result.error_message or "child task failed")

        return decrypt_run_output(
            result.payload or {}, self._admin_client.config.payload_encryptor
        )

    async def _aio_ref_result_for_spawned_child(
        self,
        child: DurableSpawnResult,
        consumed_callback: asyncio.Future[DurableTaskEventLogEntryResult],
        task_names: list[str],
    ) -> dict[str, Any]:
        workflow_run_id = child.workflow_run_external_id

        try:
            output = await self._aio_result_for_spawned_child(
                node_id=child.node_id,
                branch_id=child.branch_id,
                workflow_name=child.workflow_name,
                consumed_callback=consumed_callback,
            )
        except TaskRunError as e:
            ## the event log records a cancelled child as a failure
            details = await asyncio.to_thread(
                self._admin_client.get_details, workflow_run_id
            )

            if details.status == "CANCELLED":
                raise CancelledRunError(workflow_run_id) from None

            raise FailedTaskRunExceptionGroup(
                f"Workflow run {workflow_run_id} failed.", [e]
            ) from None

        if not output:
            return output

        ## the names aren't known for a stub workflow
        if not task_names:
            details = await asyncio.to_thread(
                self._admin_client.get_details, workflow_run_id
            )
            task_names = list(details.task_runs)

        ## the event log stores the output of a single-task run without the task's name
        return {task_names[0]: output} if len(task_names) == 1 else output

    def _ref_for_unawaited_child(
        self, child: DurableSpawnResult, task_names: list[str]
    ) -> WorkflowRunRef:
        consumed_callback = self._durable_listener.consume_callback_without_blocking(
            durable_task_external_id=self._task_run_external_id,
            invocation_count=self.invocation_count,
            branch_id=child.branch_id,
            node_id=child.node_id,
        )

        return self._admin_client.get_workflow_run(
            child.workflow_run_external_id,
            get_durable_result=partial(
                self._aio_ref_result_for_spawned_child,
                child=child,
                consumed_callback=consumed_callback,
                task_names=task_names,
            ),
        )

    async def _ensure_stream_started(self) -> None:
        await self._durable_listener.ensure_started(self._action.worker_id)

    @property
    def invocation_count(self) -> int:
        return self._action.durable_task_invocation_count or 1

    ## IMPORTANT: This method is instrumented by HatchetInstrumentor._wrap_aio_memo.
    ## Keep the signature in sync with the instrumentor wrapper.
    async def _aio_memo(
        self,
        fn: Callable[PMemo, Awaitable[TMemo]],
        result_validator: type[TMemo],
        /,
        *args: PMemo.args,
        **kwargs: PMemo.kwargs,
    ) -> TMemo:
        """
        Memoize a function by storing its result in durable storage. This is useful for caching the results of expensive computations that you don't want to repeat on every workflow replay without needing to spawn a child workflow or set up an external cache. The function signature is intended to behave similarly to `asyncio.to_thread` or other similar uses of partially applied functions, where you pass in the function and its arguments separately.

        Note that memoization is performed at the _task run_ level, meaning you cannot cache across tasks (whether they're part of the same workflow or otherwise).

        :param fn: The function to compute the value to be memoized. This should be an async function that returns the value to be memoized.
        :param result_validator: The type of the result to be memoized. This is used for validating the result when it's retrieved from durable storage and for properly serializing the result of the function call. This is required and generally we recommend using either a Pydantic model, a dataclass, or a TypedDict, but you can also use `dict` as an escape hatch.
        :param *args: The arguments to pass to the function when computing the value to be memoized. These are used for computing the memoization key, so that different arguments will result in different cached values.
        :param **kwargs: The keyword arguments to pass to the function when computing the value to be memoized. These are used for computing the memoization key, so that different keyword arguments will result in different cached values.

        :return: The memoized value, either retrieved from durable storage or computed by calling the function.

        :raises TypeError: If the engine responds with an unexpected acknowledgement.
        """
        listener = self._durable_listener

        run_external_id = self._task_run_external_id
        adapter = TypeAdapter(result_validator)

        key = _compute_memo_key(self._task_run_external_id, *args, **kwargs)

        async with self._send_event_lock:
            ack = await listener.send_event(
                durable_task_external_id=run_external_id,
                invocation_count=self.invocation_count,
                event=MemoEvent(memo_key=key, result=None),
            )

        if not isinstance(ack, DurableTaskEventMemoAck):
            raise TypeError(f"Expected memo ack, got {type(ack).__name__}")

        _ = listener.consume_callback_without_blocking(
            durable_task_external_id=run_external_id,
            invocation_count=self.invocation_count,
            branch_id=ack.branch_id,
            node_id=ack.node_id,
        )

        if ack.memo_already_existed and ack.memo_result_payload is None:
            logger.warning(
                "memo key found in durable storage but no data was returned. rerunning the function to recompute the value. "
            )

        if ack.memo_already_existed and ack.memo_result_payload:
            serialized_result = ack.memo_result_payload
            result = adapter.validate_json(
                serialized_result, context=HATCHET_PYDANTIC_SENTINEL
            )
        else:
            result = await fn(*args, **kwargs)
            serialized_result = adapter.dump_json(
                result, context=HATCHET_PYDANTIC_SENTINEL
            )

            await self._ensure_stream_started()

            await listener.send_memo_completed_notification(
                durable_task_external_id=run_external_id,
                node_id=ack.node_id,
                branch_id=ack.branch_id,
                invocation_count=self.invocation_count,
                memo_result_payload=serialized_result,
                memo_key=key,
            )

        return result

    async def _now(self) -> MemoNowResult:
        ts = await asyncio.to_thread(datetime.now, UTC)
        return MemoNowResult(ts=ts)

    async def aio_now(self) -> datetime:
        """
        Get the current timestamp. This is a wrapper around `datetime.now()` that is memoized using durable storage, so that it will return the same timestamp across replays of the same task run.

        :return: The current timestamp, memoized across replays of the same task run.
        """
        now = await self._aio_memo(
            self._now,
            MemoNowResult,
        )

        return now.ts

    async def aio_sleep_until(
        self, wake_at: datetime, *, label: str | None = None
    ) -> SleepResult:
        """
        Durably sleep until a specific timestamp.

        :param wake_at: The timestamp to sleep until. If it is in the past, the sleep completes immediately.
        :param label: An optional label to attach to the sleep. This is useful for debugging and observability purposes, and will be propagated to the event log on the dashboard.

        :return: A SleepResult containing the actual duration slept, which may be different from the intended duration if the workflow was evicted and resumed.
        """
        now = await self.aio_now()

        return await self.aio_sleep_for(max(wake_at - now, timedelta(0)), label=label)
