import asyncio
import ctypes
import json
import re
from collections.abc import Callable
from concurrent.futures import ThreadPoolExecutor
from dataclasses import is_dataclass
from textwrap import dedent
from threading import Thread, current_thread
from typing import TYPE_CHECKING, Any, Literal, cast, overload

from pydantic import BaseModel

from hatchet_sdk.clients.admin import AdminClient
from hatchet_sdk.clients.dispatcher.dispatcher import DispatcherClient
from hatchet_sdk.clients.listeners.durable_event_listener import (
    DurableEventListener,
)
from hatchet_sdk.clients.listeners.run_event_listener import RunEventListenerClient
from hatchet_sdk.clients.listeners.workflow_listener import PooledWorkflowRunListener
from hatchet_sdk.config import ClientConfig
from hatchet_sdk.context.context import Context, DurableContext
from hatchet_sdk.contracts.dispatcher_pb2 import (
    STEP_EVENT_TYPE_COMPLETED,
    STEP_EVENT_TYPE_FAILED,
    STEP_EVENT_TYPE_STARTED,
)
from hatchet_sdk.encryption import (
    decrypt_payload_if_encrypted,
    is_encrypted_payload,
    validate_payload,
)
from hatchet_sdk.engine_version import MinEngineVersion, semver_less_than
from hatchet_sdk.exceptions import (
    IllegalTaskOutputError,
    NonRetryableError,
    RetryAfterError,
    TaskRunError,
)
from hatchet_sdk.features.events import EventClient
from hatchet_sdk.features.runs import RunsClient
from hatchet_sdk.logger import logger
from hatchet_sdk.runnables.action import (
    Action,
    ActionKey,
    ActionType,
    BatchEventItem,
)
from hatchet_sdk.runnables.contextvars import (
    ctx_action_key,
    ctx_additional_metadata,
    ctx_durable_context,
    ctx_hatchet_context,
    ctx_hatchet_span_attributes,
    ctx_task_retry_count,
    ctx_task_run_external_id,
    ctx_worker_id,
    ctx_workflow_run_id,
    spawn_index_lock,
    task_count,
    workflow_spawn_indices,
)
from hatchet_sdk.runnables.task import Task
from hatchet_sdk.runnables.types import (
    BatchMemberId,
    R,
    TWorkflowInput,
)
from hatchet_sdk.serde import HATCHET_PYDANTIC_SENTINEL
from hatchet_sdk.types.labels import WorkerLabel
from hatchet_sdk.utils.cache import BoundedDict
from hatchet_sdk.utils.serde import remove_null_unicode_character
from hatchet_sdk.utils.typing import STOP_LOOP_TYPE, JSONSerializableMapping
from hatchet_sdk.worker.action_listener_process import (
    ActionEvent,
    QueuedBatchActionEvent,
)
from hatchet_sdk.worker.durable_eviction.cache import DurableRunRecord
from hatchet_sdk.worker.durable_eviction.manager import DurableEvictionManager
from hatchet_sdk.worker.runner.utils.capture_logs import (
    AsyncLogSender,
    ContextVarToCopy,
    ContextVarToCopyDict,
    ContextVarToCopyHatchetContext,
    ContextVarToCopyInt,
    ContextVarToCopyOtelContext,
    ContextVarToCopySpanAttributes,
    ContextVarToCopyStr,
    set_context_vars,
)
from hatchet_sdk.worker.slot_usage import (
    SharedSlotUsageByPool,
    add_slot_requests,
    publish_slot_usage,
    subtract_slot_requests,
)

if TYPE_CHECKING:
    from multiprocessing import Queue

    from hatchet_sdk.utils.typing import STOP_LOOP_TYPE

try:
    from opentelemetry import context as otel_context

    _opentelemetry_is_installed = True
except ImportError:
    _opentelemetry_is_installed = False


class Runner:
    def __init__(
        self,
        event_queue: "Queue[ActionEvent | QueuedBatchActionEvent | STOP_LOOP_TYPE]",
        config: ClientConfig,
        slots: int,
        durable_slots: int,
        action_registry: dict[str, Task[TWorkflowInput, R]],
        labels: list[WorkerLabel],
        lifespan_context: Any | None,  # noqa: ANN401
        log_sender: AsyncLogSender,
        engine_version: str | None = None,
        shared_slot_usage_by_pool: SharedSlotUsageByPool | None = None,
    ) -> None:
        self.config = config
        self.engine_version = engine_version
        self.shared_slot_usage_by_pool = shared_slot_usage_by_pool or {}
        self.slot_requests_by_running_task: dict[ActionKey, dict[str, int]] = {}
        self.used_slots_by_pool: dict[str, int] = {}

        self.slots = slots
        self.durable_slots = durable_slots
        self.tasks: dict[ActionKey, asyncio.Task[Any]] = {}  # Store run ids and futures
        self.contexts: dict[ActionKey, Context] = {}  # Store run ids and contexts
        self.cancellations = BoundedDict[str, bool](maxsize=1000)
        self.action_registry = action_registry or {}

        self.event_queue = event_queue

        # The thread pool is used for synchronous functions which need to run concurrently
        self.thread_pool = ThreadPoolExecutor(max_workers=slots)
        self.threads: dict[ActionKey, Thread] = {}  # Store run ids and threads
        self.running_tasks = set[asyncio.Task[Exception | None]]()

        self.killing = False

        self.dispatcher_client = DispatcherClient(self.config)
        self.workflow_run_event_listener = RunEventListenerClient(self.config)
        self.workflow_listener = PooledWorkflowRunListener(self.config)
        self.admin_client = AdminClient(
            self.config,
            self.workflow_listener,
            self.workflow_run_event_listener,
        )

        self.runs_client = RunsClient(
            config=self.config,
            workflow_run_event_listener=self.workflow_run_event_listener,
            workflow_run_listener=self.workflow_listener,
            admin_client=self.admin_client,
        )
        self.event_client = EventClient(self.config)

        has_durable_tasks = any(
            task._is_durable for task in self.action_registry.values()
        )
        self._supports_retry_after = bool(
            engine_version
            and not semver_less_than(engine_version, MinEngineVersion.RETRY_AFTER)
        )

        self.durable_event_listener: DurableEventListener | None = (
            DurableEventListener(
                self.config,
                admin_client=self.admin_client,
                on_server_evict=self._server_evict_callback,
            )
            if has_durable_tasks
            else None
        )

        self.durable_event_listener_task: asyncio.Task[None] | None = None
        self.durable_eviction_manager: DurableEvictionManager | None = None

        self.worker_labels = labels

        self.lifespan_context = lifespan_context
        self.log_sender = log_sender
        self.worker_id: str | None = None

        self.monitoring_task: asyncio.Task[None] | None = None
        if self.config.enable_thread_pool_monitoring:
            self.start_background_monitoring()

    def create_workflow_run_url(self, action: Action) -> str:
        return f"{self.config.server_url}/workflow-runs/{action.workflow_run_id}?tenant={action.tenant_id}"

    def run(self, action: Action) -> None:
        if self.worker_id is None:
            self.worker_id = action.worker_id

            if isinstance(self.durable_event_listener, DurableEventListener):
                self.durable_event_listener_task = asyncio.create_task(
                    self.durable_event_listener.ensure_started(action.worker_id)
                )
                self.durable_eviction_manager = DurableEvictionManager(
                    durable_slots=self.durable_slots,
                    cancel_local=self._eviction_cancel_callback,
                    request_eviction_with_ack=self._eviction_request,
                )
                self.durable_eviction_manager.start()

        match action.action_type:
            case ActionType.START_STEP_RUN:
                log = (
                    f"run: start task: {action.action_id}/{action.task_run_external_id}"
                )
                logger.info(log)
                t = asyncio.create_task(self.handle_start_task_run(action))
            case ActionType.CANCEL_STEP_RUN:
                log = f"cancel: task run:  {action.action_id}/{action.task_run_external_id}/{action.retry_count}"
                logger.info(log)
                t = asyncio.create_task(self.handle_cancel_action(action))
            case ActionType.START_BATCH:
                log = f"run: start batch: {action.action_id}/{action.batch_id}"
                logger.info(log)
                t = asyncio.create_task(self.handle_start_batch(action))
            case _:
                log = f"unknown action type: {action.action_type}"
                logger.error(log)
                return

        self.running_tasks.add(t)
        t.add_done_callback(lambda task: self.running_tasks.discard(task))

    def _eviction_cancel_callback(self, key: ActionKey) -> None:
        """Called from DurableEvictionManager when it evicts a run."""
        if key in self.contexts:
            ctx = self.contexts[key]
            ctx._set_cancellation_flag()
            if isinstance(
                self.durable_event_listener, DurableEventListener
            ) and isinstance(ctx, DurableContext):
                self.durable_event_listener.cleanup_task_state(
                    ctx._task_run_external_id, ctx.invocation_count
                )
            self.cancellations[key] = True
        if key in self.tasks:
            self.tasks[key].cancel()

    def _server_evict_callback(
        self, durable_task_external_id: str, invocation_count: int
    ) -> None:
        """Called from DurableEventListener when the server notifies a stale invocation."""
        if self.durable_eviction_manager is not None:
            self.durable_eviction_manager.handle_server_eviction(
                durable_task_external_id, invocation_count
            )

    async def _eviction_request(self, key: ActionKey, rec: DurableRunRecord) -> None:
        """Called from DurableEvictionManager when it needs to request eviction from the server."""
        if not isinstance(self.durable_event_listener, DurableEventListener):
            return
        invocation_count = 1
        if key in self.contexts:
            ctx = self.contexts[key]
            if isinstance(ctx, DurableContext):
                invocation_count = ctx.invocation_count
        await self.durable_event_listener.send_evict_invocation(
            durable_task_external_id=rec.task_run_external_id,
            invocation_count=invocation_count,
            reason=rec.eviction_reason,
        )

    def _retry_after_ms(
        self, e: BaseException, action_id: str, retries: int
    ) -> int | None:
        if not isinstance(e, RetryAfterError):
            return None

        if not self._supports_retry_after:
            logger.warning(
                f"RetryAfterError requires engine >= {MinEngineVersion.RETRY_AFTER.value} "
                f"(connected: {self.engine_version or 'unknown'}). Task {action_id} raised it, so the engine "
                f"will handle the failure with the task's retry policy (retries={retries}) instead of the requested delay."
            )

        return e.after_ms

    def task_run_callback(
        self, action: Action, t: Task[TWorkflowInput, R], ctx: Context
    ) -> Callable[[asyncio.Task[Any]], None]:
        def inner_callback(task: asyncio.Task[Any]) -> None:
            self.cleanup_run_id(action.key)
            was_cancelled = self.cancellations.pop(action.key, False)

            if was_cancelled or task.cancelled():
                return

            try:
                output = task.result()
            except Exception as e:
                should_not_retry = isinstance(e, NonRetryableError)
                retry_after_ms = self._retry_after_ms(e, action.action_id, t._retries)

                exc = TaskRunError._from_exception(e, action.task_run_external_id)

                # This except is coming from the application itself, so we want to send that to the Hatchet instance
                self.event_queue.put(
                    ActionEvent(
                        action=action,
                        type=STEP_EVENT_TYPE_FAILED,
                        payload=exc._serialize(include_metadata=True),
                        should_not_retry=should_not_retry,
                        retry_after_ms=retry_after_ms,
                    )
                )

                # log as info if we're going to retry or we explicitly should _not_ retry
                # so that e.g. Sentry does not get reported multiple exceptions from multiple retries of a single task
                log_as_info = should_not_retry or action.retry_count < t._retries

                log_with_level = logger.info if log_as_info else logger.exception

                log_with_level(
                    f"failed task run: {action.action_id}/{action.task_run_external_id}\n{exc._serialize(include_metadata=False)}"
                )

                return

            try:
                output = self.serialize_output(t, output, ctx._output_key_name)

                self.event_queue.put(
                    ActionEvent(
                        action=action,
                        type=STEP_EVENT_TYPE_COMPLETED,
                        payload=output,
                        should_not_retry=False,
                    )
                )
            except IllegalTaskOutputError as e:
                exc = TaskRunError._from_exception(e, action.task_run_external_id)
                self.event_queue.put(
                    ActionEvent(
                        action=action,
                        type=STEP_EVENT_TYPE_FAILED,
                        payload=exc._serialize(include_metadata=True),
                        should_not_retry=False,
                    )
                )

                logger.exception(
                    f"failed task run: {action.action_id}/{action.task_run_external_id}\n{exc._serialize(include_metadata=False)}"
                )

                return

            logger.info(
                f"finished task run: {action.action_id}/{action.task_run_external_id}"
            )

        return inner_callback

    def thread_action_func(
        self,
        ctx: Context,
        task: Task[TWorkflowInput, R],
        action: Action,
        dependencies: dict[str, Any],
    ) -> R:
        if action.task_run_external_id:
            self.threads[action.key] = current_thread()

        return task._call(ctx, dependencies)

    # We wrap all actions in an async func
    async def async_wrapped_action_func(
        self,
        ctx: Context,
        task: Task[TWorkflowInput, R],
        action: Action,
    ) -> R:
        ctx_task_run_external_id.set(action.task_run_external_id)
        ctx_workflow_run_id.set(action.workflow_run_id)
        ctx_worker_id.set(action.worker_id)
        ctx_action_key.set(action.key)
        ctx_additional_metadata.set(action.additional_metadata)
        ctx_task_retry_count.set(action.retry_count)
        ctx_durable_context.set(
            ctx if isinstance(ctx, DurableContext) and task._is_durable else None
        )

        async with task._unpack_dependencies_with_cleanup(ctx) as dependencies:
            try:
                if task._is_async_function:
                    return await task._aio_call(ctx, dependencies)

                context_vars_to_copy = [
                    ContextVarToCopy(
                        var=ContextVarToCopyStr(
                            name="ctx_task_run_external_id",
                            value=action.task_run_external_id,
                        )
                    ),
                    ContextVarToCopy(
                        var=ContextVarToCopyStr(
                            name="ctx_workflow_run_id",
                            value=action.workflow_run_id,
                        )
                    ),
                    ContextVarToCopy(
                        var=ContextVarToCopyStr(
                            name="ctx_worker_id",
                            value=action.worker_id,
                        )
                    ),
                    ContextVarToCopy(
                        var=ContextVarToCopyStr(
                            name="ctx_action_key",
                            value=action.key,
                        )
                    ),
                    ContextVarToCopy(
                        var=ContextVarToCopyDict(
                            name="ctx_additional_metadata",
                            value=action.additional_metadata,
                        )
                    ),
                    ContextVarToCopy(
                        var=ContextVarToCopyInt(
                            name="ctx_task_retry_count",
                            value=action.retry_count,
                        )
                    ),
                    ContextVarToCopy(
                        var=ContextVarToCopyHatchetContext(
                            name="ctx_hatchet_context",
                            value=ctx,
                        )
                    ),
                    ContextVarToCopy(
                        var=ContextVarToCopySpanAttributes(
                            name="ctx_hatchet_span_attributes",
                            value=ctx_hatchet_span_attributes.get(),
                        )
                    ),
                    ContextVarToCopy(
                        var=ContextVarToCopyOtelContext(
                            name="ctx_otel_context",
                            value=(
                                otel_context.get_current()  # pyright: ignore[reportPossiblyUnboundVariable]
                                if _opentelemetry_is_installed
                                else None
                            ),
                        )
                    ),
                ]

                def run_action_in_thread() -> R:
                    # we must copy the context vars to the new thread, as only asyncio natively supports
                    # contextvars
                    set_context_vars(context_vars_to_copy)
                    return self.thread_action_func(ctx, task, action, dependencies)

                loop = asyncio.get_event_loop()
                return await loop.run_in_executor(
                    self.thread_pool, run_action_in_thread
                )
            finally:
                self.cleanup_run_id(action.key)

    def _cast_input(
        self, task: Task[TWorkflowInput, R], input: JSONSerializableMapping
    ) -> tuple[TWorkflowInput, str | None]:
        payload_encryptor = task._workflow._payload_encryptor
        decrypted_input: Any = input
        key_name: str | None = None

        if payload_encryptor is not None:
            decrypted_input = decrypt_payload_if_encrypted(input, payload_encryptor)
            key_name = payload_encryptor.get_key_name(decrypted_input)

        if not task._workflow.input_validator:
            return cast("TWorkflowInput", None), key_name

        if (
            task._workflow._config.encrypt_payloads
            and input
            and not is_encrypted_payload(input)
        ):
            logger.warning(
                f"`{task._workflow.name}` sets `encrypt_payloads=True`, but this run's input was sent in plain text. "
                "Only inputs sent through a workflow or task object declared with `encrypt_payloads=True` are encrypted."
            )

        validated_input = validate_payload(
            task._workflow.input_validator,
            decrypt_payload_if_encrypted(decrypted_input, payload_encryptor),
            hide_input_values_in_errors=task._workflow._config.encrypt_payloads
            or is_encrypted_payload(input),
        )

        return validated_input, key_name

    def _create_batch_input(
        self, task: Task[TWorkflowInput, R], action: Action
    ) -> dict[BatchMemberId, tuple[TWorkflowInput, str | None]]:
        if not action.batch_items:
            return {}

        return {
            i: self._cast_input(task, item.payload.input)
            for i, item in action.batch_items.items()
        }

    async def handle_start_batch(self, action: Action) -> None:
        action_id = action.action_id
        task = self.action_registry.get(action_id)

        if task is None:
            logger.error(f"No task registered for batch action '{action_id}'")
            return

        if not action.batch_items:
            logger.error(f"START_BATCH received with no items for action '{action_id}'")
            return

        self.event_queue.put(
            QueuedBatchActionEvent(
                action=action,
                type=STEP_EVENT_TYPE_STARTED,
                items=[
                    BatchEventItem(task_run_external_id=ext_id)
                    for ext_id in action.batch_items
                ],
            )
        )

        context = self.create_context(action=action, task=task, is_durable=False)

        self._start_counting_slots(action.key, {"default": 1})

        try:
            inputs_and_key_names = self._create_batch_input(task, action)
            task_inputs = {
                i: task_input for i, (task_input, _) in inputs_and_key_names.items()
            }
            key_names = {
                i: key_name for i, (_, key_name) in inputs_and_key_names.items()
            }

            if task._is_async_function:
                outputs = await cast("Any", task._fn)(task_inputs, context)
            else:
                loop = asyncio.get_running_loop()
                outputs = await loop.run_in_executor(
                    self.thread_pool,
                    lambda: cast("Any", task._fn)(task_inputs, context),
                )

            if context.is_cancelled:
                return

            broadcast = task._batch is not None and task._batch.broadcast_output

            if broadcast:
                try:
                    serialized_by_key_name = {
                        key_name: self.serialize_output(task, outputs, key_name)
                        for key_name in set(key_names.values())
                    }
                    if not all(serialized_by_key_name.values()):
                        raise ValueError(
                            f"Batch task {action_id} returned empty broadcast output"
                        )
                except Exception as e:
                    should_not_retry = isinstance(e, NonRetryableError)
                    retry_after_ms = self._retry_after_ms(e, action_id, task._retries)
                    self.event_queue.put(
                        QueuedBatchActionEvent(
                            action=action,
                            type=STEP_EVENT_TYPE_FAILED,
                            items=[
                                BatchEventItem(
                                    task_run_external_id=ext_id,
                                    payload=TaskRunError._from_exception(
                                        e, ext_id
                                    )._serialize(include_metadata=True),
                                    should_not_retry=should_not_retry,
                                    retry_after_ms=retry_after_ms,
                                )
                                for ext_id in action.batch_items
                            ],
                        )
                    )
                else:
                    self.event_queue.put(
                        QueuedBatchActionEvent(
                            action=action,
                            type=STEP_EVENT_TYPE_COMPLETED,
                            items=[
                                BatchEventItem(
                                    task_run_external_id=ext_id,
                                    payload=serialized_by_key_name[key_names[ext_id]],
                                )
                                for ext_id in action.batch_items
                            ],
                        )
                    )
            else:
                if not isinstance(outputs, dict):
                    raise ValueError(
                        f"Batch task '{action_id}' must return a dict of outputs"
                    )

                outputs_by_task_run_id = cast("dict[BatchMemberId, object]", outputs)

                if len(outputs_by_task_run_id) != len(action.batch_items):
                    raise ValueError(
                        f"Batch task '{action_id}' returned {len(outputs_by_task_run_id)} outputs for {len(action.batch_items)} inputs"
                    )

                output_ids = set(outputs_by_task_run_id)
                input_ids = set(action.batch_items)
                if diff := output_ids.difference(input_ids):
                    raise ValueError(
                        f"Batch task '{action_id}' returned outputs for unknown task run ids: {diff}"
                    )

                completed_items: list[BatchEventItem] = []
                failed_items: list[BatchEventItem] = []

                for task_run_external_id, output in outputs_by_task_run_id.items():
                    try:
                        serialized = self.serialize_output(
                            task, output, key_names[task_run_external_id]
                        )
                        if not serialized:
                            raise ValueError(
                                f"Batch task {action_id} has task run id {task_run_external_id} with empty output"
                            )
                    except Exception as e:
                        exc = TaskRunError._from_exception(e, task_run_external_id)
                        failed_items.append(
                            BatchEventItem(
                                task_run_external_id=task_run_external_id,
                                payload=exc._serialize(include_metadata=True),
                                should_not_retry=False,
                            )
                        )
                        continue

                    completed_items.append(
                        BatchEventItem(
                            task_run_external_id=task_run_external_id,
                            payload=serialized,
                        )
                    )

                if completed_items:
                    self.event_queue.put(
                        QueuedBatchActionEvent(
                            action=action,
                            type=STEP_EVENT_TYPE_COMPLETED,
                            items=completed_items,
                        )
                    )

                if failed_items:
                    self.event_queue.put(
                        QueuedBatchActionEvent(
                            action=action,
                            type=STEP_EVENT_TYPE_FAILED,
                            items=failed_items,
                        )
                    )

        except Exception as e:
            logger.exception(
                f"Batch task '{action_id}' failed for batch {action.batch_id}"
            )
            should_not_retry = isinstance(e, NonRetryableError)
            retry_after_ms = self._retry_after_ms(e, action_id, task._retries)
            self.event_queue.put(
                QueuedBatchActionEvent(
                    action=action,
                    type=STEP_EVENT_TYPE_FAILED,
                    items=[
                        BatchEventItem(
                            task_run_external_id=ext_id,
                            payload=TaskRunError._from_exception(e, ext_id)._serialize(
                                include_metadata=True
                            ),
                            should_not_retry=should_not_retry,
                            retry_after_ms=retry_after_ms,
                        )
                        for ext_id in action.batch_items
                    ],
                )
            )
        finally:
            self._stop_counting_slots(action.key)

    async def log_thread_pool_status(self) -> None:
        thread_pool_details = {
            "max_workers": self.slots,
            "total_threads": len(self.thread_pool._threads),
            "idle_threads": self.thread_pool._idle_semaphore._value,
            "active_threads": len(self.threads),
            "pending_tasks": len(self.tasks),
            "queue_size": self.thread_pool._work_queue.qsize(),
            "threads_alive": sum(1 for t in self.thread_pool._threads if t.is_alive()),
            "threads_daemon": sum(1 for t in self.thread_pool._threads if t.daemon),
        }

        logger.warning("thread pool detailed status %s", thread_pool_details)

    async def _start_monitoring(self) -> None:
        logger.debug("thread pool monitoring started")
        try:
            while True:
                await self.log_thread_pool_status()

                for key in self.threads:
                    if key not in self.tasks:
                        logger.debug(f"potential zombie thread found for key {key}")

                for key, task in self.tasks.items():
                    if task.done() and key in self.threads:
                        logger.debug(
                            f"task is done but thread still exists for key {key}"
                        )

                await asyncio.sleep(60)
        except asyncio.CancelledError:
            logger.warning("thread pool monitoring task cancelled")
        except Exception as e:
            logger.exception(f"error in thread pool monitoring: {e}")

    def start_background_monitoring(self) -> None:
        loop = asyncio.get_event_loop()
        self.monitoring_task = loop.create_task(self._start_monitoring())
        logger.debug("started thread pool monitoring background task")

    def _start_counting_slots(
        self, key: ActionKey, slot_requests: dict[str, int]
    ) -> None:
        if not self.shared_slot_usage_by_pool:
            return

        self._stop_counting_slots(key)
        self.slot_requests_by_running_task[key] = slot_requests
        self.used_slots_by_pool = add_slot_requests(
            self.used_slots_by_pool, slot_requests
        )
        publish_slot_usage(self.shared_slot_usage_by_pool, self.used_slots_by_pool)

    def _stop_counting_slots(self, key: ActionKey) -> None:
        slot_requests = self.slot_requests_by_running_task.pop(key, None)

        if slot_requests is None:
            return

        self.used_slots_by_pool = subtract_slot_requests(
            self.used_slots_by_pool, slot_requests
        )
        publish_slot_usage(self.shared_slot_usage_by_pool, self.used_slots_by_pool)

    def cleanup_run_id(self, key: ActionKey) -> None:
        if key in self.tasks:
            del self.tasks[key]

        self._stop_counting_slots(key)

        if key in self.threads:
            del self.threads[key]

        if key in self.contexts:
            ctx = self.contexts[key]
            if ctx._exit_flag:
                self.cancellations[key] = True
            if isinstance(
                self.durable_event_listener, DurableEventListener
            ) and isinstance(ctx, DurableContext):
                self.durable_event_listener.cleanup_task_state(
                    ctx._task_run_external_id, ctx.invocation_count
                )
            del self.contexts[key]

        if self.durable_eviction_manager is not None:
            self.durable_eviction_manager.unregister_run(key)

    @overload
    def create_context(
        self, action: Action, task: Task[Any, Any], is_durable: Literal[True] = True
    ) -> DurableContext: ...

    @overload
    def create_context(
        self, action: Action, task: Task[Any, Any], is_durable: Literal[False] = False
    ) -> Context: ...

    def create_context(
        self,
        action: Action,
        task: Task[Any, Any],
        is_durable: bool = True,
    ) -> Context | DurableContext:
        ctx = (
            DurableContext(
                action=action,
                dispatcher_client=self.dispatcher_client,
                admin_client=self.admin_client,
                event_client=self.event_client,
                durable_event_listener=self.durable_event_listener,
                runs_client=self.runs_client,
                lifespan_context=self.lifespan_context,
                log_sender=self.log_sender,
                max_attempts=task._retries + 1,
                task_name=task.name,
                workflow_name=task._workflow.name,
                durable_eviction_manager=self.durable_eviction_manager,
                worker_labels=self.worker_labels,
                payload_encryptor=task._workflow._payload_encryptor,
            )
            if is_durable
            else Context(
                action=action,
                dispatcher_client=self.dispatcher_client,
                admin_client=self.admin_client,
                event_client=self.event_client,
                durable_event_listener=self.durable_event_listener,
                runs_client=self.runs_client,
                lifespan_context=self.lifespan_context,
                log_sender=self.log_sender,
                max_attempts=task._retries + 1,
                task_name=task.name,
                workflow_name=task._workflow.name,
                worker_labels=self.worker_labels,
                payload_encryptor=task._workflow._payload_encryptor,
            )
        )

        loop = asyncio.get_running_loop()
        ctx._on_slot_released = lambda: loop.call_soon_threadsafe(
            self._stop_counting_slots, action.key
        )

        ctx_hatchet_context.set(ctx)

        return ctx

    async def handle_start_task_run(self, action: Action) -> Exception | None:
        action_name = action.action_id

        # Find the corresponding action function from the registry
        action_func = self.action_registry.get(action_name)

        if action_func:
            context = self.create_context(
                action=action,
                task=action_func,
                is_durable=True if action_func._is_durable else False,  # noqa: SIM210
            )

            self.contexts[action.key] = context
            self.event_queue.put(
                ActionEvent(
                    action=action,
                    type=STEP_EVENT_TYPE_STARTED,
                    payload=None,
                    should_not_retry=False,
                )
            )

            if action_func._is_durable and self.durable_eviction_manager is not None:
                self.durable_eviction_manager.register_run(
                    action.key,
                    task_run_external_id=action.task_run_external_id,
                    # FIXME: why is the engine returning nil for this?
                    invocation_count=action.durable_task_invocation_count or 1,
                    eviction_policy=action_func._eviction_policy,
                )

            loop = asyncio.get_event_loop()
            task = loop.create_task(
                self.async_wrapped_action_func(context, action_func, action)
            )

            task.add_done_callback(self.task_run_callback(action, action_func, context))
            self.tasks[action.key] = task
            self._start_counting_slots(action.key, action_func._slot_requests)

            task_count.increment()

            ## FIXME: Handle cancelled exceptions and other special exceptions
            ## that we don't want to suppress here
            try:
                await task
            except Exception as e:
                ## Used for the OTel instrumentor to capture exceptions
                return e

        ## Once the task run completes, we need to remove the workflow spawn index
        ## so we don't leak memory
        if action.key in workflow_spawn_indices:
            async with spawn_index_lock:
                workflow_spawn_indices.pop(action.key)

        return None

    def force_kill_thread(self, thread: Thread) -> None:
        """Terminate a python threading.Thread."""
        try:
            if not thread.is_alive():
                return

            ident = cast("int", thread.ident)

            logger.info(f"forcefully terminating thread {ident}")

            exc = ctypes.py_object(SystemExit)
            res = ctypes.pythonapi.PyThreadState_SetAsyncExc(ctypes.c_long(ident), exc)
            if res == 0:
                raise ValueError("Invalid thread ID")
            if res != 1:
                logger.error("PyThreadState_SetAsyncExc failed")

                # Call with exception set to 0 is needed to cleanup properly.
                ctypes.pythonapi.PyThreadState_SetAsyncExc(thread.ident, 0)
                raise SystemError("PyThreadState_SetAsyncExc failed")

            logger.info(f"successfully terminated thread {ident}")

            # Immediately add a new thread to the thread pool, because we've actually killed a worker
            # in the ThreadPoolExecutor
            self.thread_pool.submit(lambda: None)
        except Exception as e:
            logger.exception(f"failed to terminate thread: {e}")

    async def handle_cancel_action(self, action: Action) -> None:
        key = action.key
        try:
            # call cancel to signal the context to stop
            if key in self.contexts:
                self.contexts[key]._set_cancellation_flag()
                self.cancellations[key] = True

            await asyncio.sleep(1)

            if key in self.tasks:
                self.tasks[key].cancel()

            # check if thread is still running, if so, print a warning
            if key in self.threads:
                thread = self.threads[key]

                if self.config.enable_force_kill_sync_threads:
                    self.force_kill_thread(thread)
                    await asyncio.sleep(1)

                logger.warning(
                    f"thread {self.threads[key].ident} with key {key} is still running after cancellation. This could cause the thread pool to get blocked and prevent new tasks from running."
                )
        finally:
            self.cleanup_run_id(key)

    def serialize_output(
        self,
        task: Task[Any, Any],
        output: Any,  # noqa: ANN401
        key_name: str | None,
    ) -> str | None:
        if not output:
            return None

        if not isinstance(output, dict | BaseModel) and not is_dataclass(output):
            raise IllegalTaskOutputError(
                f"Tasks must return either a dictionary, a Pydantic BaseModel, or a dataclass which can be serialized to a JSON object. Got object of type {type(output)} instead."
            )

        try:
            serialized_output = task._validators.task_output.dump_json(
                output,  # type: ignore[arg-type]
                context=HATCHET_PYDANTIC_SENTINEL,
            ).decode("utf-8")
        except Exception as e:
            if task._workflow._config.encrypt_payloads:
                ## A custom serializer's error can quote the value it failed on, and the worker
                ## sends the message and traceback of this error to the engine in plain text.
                raise IllegalTaskOutputError(
                    f"Failed to serialize task output: {type(e).__name__}. The message is omitted because the payload is encrypted."
                ) from None

            raise IllegalTaskOutputError(f"Failed to serialize task output: {e}") from e

        if not serialized_output:
            return None

        # Checks whether a JSON-encoded null character (\u0000) is present in serialized output.
        # This matches the literal "\u0000" preceded by an odd number of backslashes, rejecting payloads
        # that will decode to the null char.
        if re.search(r"(?<!\\)(\\\\)*\\u0000", serialized_output):
            raise IllegalTaskOutputError(dedent(f"""
                Task outputs cannot contain the unicode null character \\u0000

                Please see this Discord thread: https://discord.com/channels/1088927970518909068/1384324576166678710/1386714014565928992
                Relevant Postgres documentation: https://www.postgresql.org/docs/current/datatype-json.html

                Use `hatchet_sdk.{remove_null_unicode_character.__name__}` to sanitize your output if you'd like to remove the character.
                """))

        payload_encryptor = task._workflow._payload_encryptor

        if payload_encryptor is None:
            return serialized_output

        if key_name is None:
            raise IllegalTaskOutputError(
                "Failed to encrypt task output: no key was chosen from the task's input."
            )

        try:
            return json.dumps(
                payload_encryptor.encrypt(serialized_output.encode("utf-8"), key_name)
            )
        except Exception as e:
            raise IllegalTaskOutputError(f"Failed to encrypt task output: {e}") from e

    async def evict_all_waiting_durable_runs(self) -> None:
        """Evict all waiting durable runs so the worker can drain cleanly."""
        if self.durable_eviction_manager is None:
            return

        evicted = await self.durable_eviction_manager.evict_all_waiting()
        if evicted:
            logger.info(f"evicted {evicted} waiting durable run(s) during shutdown")

    async def wait_for_tasks(self) -> None:
        running = len(self.tasks.keys())
        while running > 0:
            logger.info(f"waiting for {running} tasks to finish...")
            await asyncio.sleep(1)
            running = len(self.tasks.keys())
