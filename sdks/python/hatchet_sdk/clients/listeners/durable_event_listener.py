import asyncio
import json
import time
from collections import deque
from collections.abc import AsyncIterator, Callable
from contextlib import suppress
from dataclasses import dataclass, field
from datetime import timedelta
from typing import TYPE_CHECKING, Annotated, Literal, Self, assert_never

import grpc.aio
from pydantic import BaseModel, Field

from hatchet_sdk.clients.admin import (
    AdminClient,
)
from hatchet_sdk.config import ClientConfig
from hatchet_sdk.connection import new_conn
from hatchet_sdk.contracts.v1.dispatcher_pb2 import (
    DurableEventLogEntryRef,
    DurableTaskAwaitedCompletedEntry,
    DurableTaskCompleteMemoRequest,
    DurableTaskErrorType,
    DurableTaskEventLogEntryCompletedResponse,
    DurableTaskEvictInvocationRequest,
    DurableTaskMemoRequest,
    DurableTaskReceivedSatisfiedOrder,
    DurableTaskRequest,
    DurableTaskRequestRegisterWorker,
    DurableTaskResponse,
    DurableTaskTriggerRunsRequest,
    DurableTaskWaitForRequest,
    DurableTaskWorkerStatusRequest,
)
from hatchet_sdk.contracts.v1.dispatcher_pb2_grpc import V1DispatcherStub
from hatchet_sdk.contracts.v1.shared.condition_pb2 import DurableEventListenerConditions
from hatchet_sdk.exceptions import NonDeterminismError
from hatchet_sdk.logger import logger
from hatchet_sdk.types.trigger import TriggerWorkflowOptions
from hatchet_sdk.utils.api_auth import create_authorization_header
from hatchet_sdk.utils.cache import DurableInvocationCallbackCache, TTLCache
from hatchet_sdk.utils.typing import JSONSerializableMapping

if TYPE_CHECKING:
    from hatchet_sdk.contracts.v1.dispatcher_pb2_grpc import V1DispatcherAsyncStub

DEFAULT_RECONNECT_INTERVAL = 3  # seconds

WORKER_STATUS_RESEND_INTERVAL_SECONDS = 5.0
WORKER_STATUS_RESEND_MIN_PENDING_SECONDS = 2.0
WORKER_STATUS_MAX_ENTRIES_PER_REQUEST = 10_000


@dataclass(frozen=True)
class WaitForEvent:
    wait_for_conditions: DurableEventListenerConditions
    label: str | None


@dataclass(frozen=True)
class RunChildEvent:
    workflow_name: str
    input: str | None
    run_workflow_opts: TriggerWorkflowOptions


@dataclass(frozen=True)
class RunChildrenEvent:
    children: list[RunChildEvent]


@dataclass(frozen=True)
class MemoEvent:
    memo_key: bytes
    result: str | None


DurableTaskSendEvent = WaitForEvent | RunChildrenEvent | MemoEvent


class MaybeCachedMemoEntry(BaseModel):
    found: bool
    data: bytes | None = None


class DurableTaskRunAckEntry(BaseModel):
    node_id: int
    branch_id: int
    workflow_run_external_id: str


class DurableTaskEventRunAck(BaseModel):
    ack_type: Literal["run"] = "run"
    invocation_count: int
    durable_task_external_id: str
    run_entries: list[DurableTaskRunAckEntry] = Field(
        default_factory=list[DurableTaskRunAckEntry]
    )


class DurableTaskEventMemoAck(BaseModel):
    ack_type: Literal["memo"] = "memo"
    invocation_count: int
    durable_task_external_id: str
    branch_id: int
    node_id: int
    memo_already_existed: bool
    memo_result_payload: bytes | None = None


class DurableTaskEventWaitForAck(BaseModel):
    ack_type: Literal["wait"] = "wait"
    invocation_count: int
    durable_task_external_id: str
    branch_id: int
    node_id: int


DurableTaskEventAck = Annotated[
    DurableTaskEventRunAck | DurableTaskEventMemoAck | DurableTaskEventWaitForAck,
    Field(discriminator="ack_type"),
]


class DurableTaskEventLogEntryResult(BaseModel):
    durable_task_external_id: str
    node_id: int
    payload: JSONSerializableMapping | None
    is_failure: bool = False
    error_message: str | None = None

    @classmethod
    def from_proto(cls, proto: DurableTaskEventLogEntryCompletedResponse) -> Self:
        payload: JSONSerializableMapping | None = None
        if not proto.is_failure and proto.payload:
            payload = json.loads(proto.payload.decode("utf-8"))

        return cls(
            durable_task_external_id=proto.ref.durable_task_external_id,
            node_id=proto.ref.node_id,
            payload=payload,
            is_failure=proto.is_failure,
            error_message=proto.error_message or None,
        )


@dataclass
class ParsedKey:
    task_id: str
    signal_key: str


TaskExternalId = str
NodeId = int
BranchId = int
InvocationCount = int

PendingCallback = tuple[TaskExternalId, InvocationCount, BranchId, NodeId]
PendingEventAck = tuple[TaskExternalId, InvocationCount]
PendingEvictionAck = tuple[TaskExternalId, InvocationCount]
InvocationKey = tuple[TaskExternalId, InvocationCount]


def _swallow_future_result(
    future: asyncio.Future[DurableTaskEventLogEntryResult],
) -> None:
    if not future.cancelled():
        future.exception()


@dataclass
class OrderedSatisfiedEntryQueue:
    pending: deque[tuple[PendingCallback, "DurableTaskEventLogEntryResult"]] = field(
        default_factory=deque[tuple[PendingCallback, DurableTaskEventLogEntryResult]]
    )
    delivered: set[PendingCallback] = field(default_factory=set[PendingCallback])
    pending_keys: set[PendingCallback] = field(default_factory=set[PendingCallback])

    def enqueue(
        self, key: PendingCallback, result: "DurableTaskEventLogEntryResult"
    ) -> None:
        self.delivered.add(key)
        self.pending_keys.add(key)
        self.pending.append((key, result))

    def dequeue_head(self) -> tuple[PendingCallback, "DurableTaskEventLogEntryResult"]:
        head = self.pending.popleft()
        self.pending_keys.discard(head[0])
        return head


class DurableEventListener:
    def __init__(
        self,
        config: ClientConfig,
        admin_client: AdminClient,
        on_server_evict: Callable[[str, int], None] | None = None,
    ) -> None:
        self.config = config
        self.token = config.token
        self.admin_client = admin_client

        self._worker_id: str | None = None

        self._conn: grpc.aio.Channel | None = None
        self._stub: V1DispatcherAsyncStub | None = None
        self._stream: (
            grpc.aio.StreamStreamCall[DurableTaskRequest, DurableTaskResponse] | None
        ) = None

        self._request_queue: asyncio.Queue[DurableTaskRequest] | None = None
        self._pending_event_acks: dict[
            PendingEventAck, asyncio.Future[DurableTaskEventAck]
        ] = {}
        # The engine may have recorded an event whose ack never arrived, so its event log can be
        # ahead of what the task knows about. Recording anything else in that invocation could
        # leave a history that no replay can follow.
        self._invocations_with_unacknowledged_event: set[InvocationKey] = set()
        self._pending_eviction_acks: dict[PendingEvictionAck, asyncio.Future[None]] = {}
        self._pending_callbacks = DurableInvocationCallbackCache[
            asyncio.Future[DurableTaskEventLogEntryResult]
        ](on_evict=self._cancel_superseded_callback)

        # Satisfied entries held in server delivery order until their waiters can
        # consume them without overtaking an earlier-delivered entry.
        # The TTL only garbage-collects queues for invocations that died
        # without consuming everything; the server stall-evicts long before.
        self._ordered_satisfied_entries: TTLCache[
            InvocationKey, OrderedSatisfiedEntryQueue
        ] = TTLCache(ttl=timedelta(minutes=5))

        # Reported in worker status requests so that after a reconnect the server resumes
        # ordered delivery where this worker left off instead of waiting for orders it already sent.
        self._highest_received_satisfied_orders: dict[InvocationKey, int] = {}

        self._receive_task: asyncio.Task[None] | None = None
        self._send_task: asyncio.Task[None] | None = None
        self._running = False
        self._start_lock = asyncio.Lock()
        self._worker_status_send_scheduled = False
        self._newly_waiting_keys: set[PendingCallback] = set()
        self._waiting_since: dict[PendingCallback, float] = {}

        self._on_server_evict = on_server_evict

    @property
    def worker_id(self) -> str | None:
        return self._worker_id

    def _cancel_superseded_callback(
        self,
        _key: PendingCallback,
        future: asyncio.Future[DurableTaskEventLogEntryResult],
    ) -> None:
        if not future.done():
            future.cancel()

    async def _connect(self) -> None:
        if self._conn is not None:
            with suppress(Exception):
                await self._conn.close()

        logger.info("durable event listener connecting...")

        # Requests enqueued while the stream was down must survive the
        # reconnect: a durable run that registers an event during the gap
        # would otherwise await its ack forever. Swap in a fresh queue for
        # the new stream (which also stops the old stream's request
        # iterator), then carry any unsent requests over.
        old_queue = self._request_queue

        self._conn = new_conn(self.config, aio=True)
        self._stub = V1DispatcherStub(self._conn)
        self._request_queue = asyncio.Queue()

        self._stream = self._stub.DurableTask(
            self._request_iterator(),
            metadata=create_authorization_header(self.token),
        )

        await self._register_worker()
        self._enqueue_worker_status()

        if old_queue is not None:
            carried_over = 0
            while True:
                try:
                    self._request_queue.put_nowait(old_queue.get_nowait())
                    carried_over += 1
                except asyncio.QueueEmpty:
                    break
            if carried_over:
                logger.info(
                    f"durable event listener carried over {carried_over} queued request(s) across reconnect"
                )

        logger.info("durable event listener connected")

    async def start(self, worker_id: str) -> None:
        async with self._start_lock:
            if self._running:
                return

            self._worker_id = worker_id
            self._running = True

            await self._connect()

            self._receive_task = asyncio.create_task(self._receive_loop())
            self._send_task = asyncio.create_task(self._send_loop())

    async def ensure_started(self, worker_id: str) -> None:
        if not self._running:
            await self.start(worker_id)

    async def stop(self) -> None:
        self._running = False
        self._ordered_satisfied_entries.stop_eviction_job()

        self._fail_all_pending(Exception("DurableListener stopped"))

        if self._receive_task:
            self._receive_task.cancel()
            with suppress(asyncio.CancelledError):
                await self._receive_task

        if self._send_task:
            self._send_task.cancel()
            with suppress(asyncio.CancelledError):
                await self._send_task

        if self._conn:
            await self._conn.close()

    async def _request_iterator(self) -> AsyncIterator[DurableTaskRequest]:
        queue = self._request_queue
        if queue is None:
            raise RuntimeError("Request queue not initialized")

        while self._running and self._request_queue is queue:
            with suppress(asyncio.TimeoutError):
                yield await asyncio.wait_for(queue.get(), timeout=1.0)

    async def _send_loop(self) -> None:
        while self._running:
            await asyncio.sleep(WORKER_STATUS_RESEND_INTERVAL_SECONDS)
            self._enqueue_worker_status_for_long_pending_waiters()

    def _register_waiting_key(self, key: PendingCallback) -> None:
        self._waiting_since[key] = time.monotonic()
        self._newly_waiting_keys.add(key)

    def _schedule_worker_status_send(self) -> None:
        if self._worker_status_send_scheduled:
            return

        self._worker_status_send_scheduled = True
        asyncio.get_running_loop().call_soon(self._send_newly_waiting_worker_status)

    def _send_newly_waiting_worker_status(self) -> None:
        self._worker_status_send_scheduled = False
        keys = [k for k in self._newly_waiting_keys if k in self._pending_callbacks]
        self._newly_waiting_keys.clear()
        self._enqueue_worker_status_for(keys)

    def _enqueue_worker_status_for_long_pending_waiters(self) -> None:
        cutoff = time.monotonic() - WORKER_STATUS_RESEND_MIN_PENDING_SECONDS
        self._waiting_since = {
            k: since
            for k, since in self._waiting_since.items()
            if k in self._pending_callbacks
        }
        self._enqueue_worker_status_for(
            [k for k, since in self._waiting_since.items() if since <= cutoff]
        )

    def _enqueue_worker_status(self) -> None:
        self._newly_waiting_keys.clear()
        self._enqueue_worker_status_for(list(self._pending_callbacks))

    def _enqueue_worker_status_for(self, keys: list[PendingCallback]) -> None:
        if self._request_queue is None or self._worker_id is None or not keys:
            return

        for start in range(0, len(keys), WORKER_STATUS_MAX_ENTRIES_PER_REQUEST):
            chunk = keys[start : start + WORKER_STATUS_MAX_ENTRIES_PER_REQUEST]
            invocations_in_chunk = {
                (task_ext_id, inv_count) for (task_ext_id, inv_count, _, _) in chunk
            }
            request = DurableTaskRequest(
                worker_status=DurableTaskWorkerStatusRequest(
                    worker_id=self._worker_id,
                    waiting_entries=[
                        DurableTaskAwaitedCompletedEntry(
                            durable_task_external_id=task_ext_id,
                            invocation_count=inv_count,
                            node_id=node_id,
                            branch_id=branch_id,
                        )
                        for (task_ext_id, inv_count, branch_id, node_id) in chunk
                    ],
                    received_satisfied_orders=[
                        DurableTaskReceivedSatisfiedOrder(
                            durable_task_external_id=task_ext_id,
                            invocation_count=inv_count,
                            highest_received_satisfied_order=self._highest_received_satisfied_orders[
                                (task_ext_id, inv_count)
                            ],
                        )
                        for (task_ext_id, inv_count) in invocations_in_chunk
                        if (task_ext_id, inv_count)
                        in self._highest_received_satisfied_orders
                    ],
                )
            )
            self._request_queue.put_nowait(request)

    def _fail_pending_acks(self, exc: Exception) -> None:
        for future in self._pending_event_acks.values():
            if not future.done():
                future.set_exception(exc)
        self._pending_event_acks.clear()

        for eviction_future in self._pending_eviction_acks.values():
            if not eviction_future.done():
                eviction_future.set_exception(exc)
        self._pending_eviction_acks.clear()

    def _fail_all_pending(self, exc: Exception) -> None:
        self._fail_pending_acks(exc)

        for future in self._pending_callbacks.values():
            if not future.done():
                future.set_exception(exc)
        self._pending_callbacks.clear()
        self._ordered_satisfied_entries.clear()
        self._highest_received_satisfied_orders.clear()

    async def _receive_loop(self) -> None:
        while self._running:
            if not self._stream:
                await asyncio.sleep(DEFAULT_RECONNECT_INTERVAL)
                continue

            try:
                async for response in self._stream:
                    await self._handle_response(response)

                if self._running:
                    logger.warning(
                        f"durable event listener disconnected (EOF), reconnecting in {DEFAULT_RECONNECT_INTERVAL}s..."
                    )
                    self._fail_pending_acks(
                        ConnectionResetError("durable stream disconnected")
                    )
                    await asyncio.sleep(DEFAULT_RECONNECT_INTERVAL)
                    await self._connect()

            except grpc.aio.AioRpcError as e:
                if e.code() == grpc.StatusCode.CANCELLED:
                    break
                logger.warning(
                    f"durable event listener disconnected: code={e.code()}, details={e.details()}, reconnecting in {DEFAULT_RECONNECT_INTERVAL}s..."
                )
                if self._running:
                    self._fail_pending_acks(
                        ConnectionResetError(
                            f"durable stream error: {e.code()} {e.details()}"
                        )
                    )
                    await asyncio.sleep(DEFAULT_RECONNECT_INTERVAL)
                    try:
                        await self._connect()
                    except Exception:
                        logger.exception("failed to reconnect durable event listener")

            except asyncio.CancelledError:
                break

            except Exception as e:
                logger.exception(f"unexpected error in durable event listener: {e}")
                if self._running:
                    self._fail_pending_acks(e)
                    await asyncio.sleep(DEFAULT_RECONNECT_INTERVAL)
                    try:
                        await self._connect()
                    except Exception:
                        logger.exception("failed to reconnect durable event listener")

    async def _handle_response(self, response: DurableTaskResponse) -> None:
        if response.HasField("register_worker"):
            pass
        elif response.HasField("trigger_runs_ack"):
            trigger_ack = response.trigger_runs_ack
            event_key = (
                trigger_ack.durable_task_external_id,
                trigger_ack.invocation_count,
            )
            trigger_ack_future = self._pending_event_acks.pop(event_key, None)
            if trigger_ack_future is not None and not trigger_ack_future.done():
                trigger_ack_future.set_result(
                    DurableTaskEventRunAck(
                        invocation_count=trigger_ack.invocation_count,
                        durable_task_external_id=trigger_ack.durable_task_external_id,
                        run_entries=[
                            DurableTaskRunAckEntry(
                                node_id=e.node_id,
                                branch_id=e.branch_id,
                                workflow_run_external_id=e.workflow_run_external_id,
                            )
                            for e in trigger_ack.run_entries
                        ],
                    )
                )
        elif response.HasField("memo_ack"):
            memo_ack = response.memo_ack
            event_key = (
                memo_ack.ref.durable_task_external_id,
                memo_ack.ref.invocation_count,
            )
            memo_ack_future = self._pending_event_acks.pop(event_key, None)
            if memo_ack_future is not None and not memo_ack_future.done():
                memo_ack_future.set_result(
                    DurableTaskEventMemoAck(
                        invocation_count=memo_ack.ref.invocation_count,
                        durable_task_external_id=memo_ack.ref.durable_task_external_id,
                        node_id=memo_ack.ref.node_id,
                        branch_id=memo_ack.ref.branch_id,
                        memo_already_existed=memo_ack.memo_already_existed,
                        memo_result_payload=memo_ack.memo_result_payload or None,
                    )
                )
        elif response.HasField("wait_for_ack"):
            wait_for_ack = response.wait_for_ack
            event_key = (
                wait_for_ack.ref.durable_task_external_id,
                wait_for_ack.ref.invocation_count,
            )
            wait_for_ack_future = self._pending_event_acks.pop(event_key, None)
            if wait_for_ack_future is not None and not wait_for_ack_future.done():
                wait_for_ack_future.set_result(
                    DurableTaskEventWaitForAck(
                        invocation_count=wait_for_ack.ref.invocation_count,
                        durable_task_external_id=wait_for_ack.ref.durable_task_external_id,
                        node_id=wait_for_ack.ref.node_id,
                        branch_id=wait_for_ack.ref.branch_id,
                    )
                )
        elif response.HasField("entry_completed"):
            completed = response.entry_completed
            completed_key = (
                completed.ref.durable_task_external_id,
                completed.ref.invocation_count,
                completed.ref.branch_id,
                completed.ref.node_id,
            )
            result = DurableTaskEventLogEntryResult.from_proto(completed)
            order_key: InvocationKey = (
                completed.ref.durable_task_external_id,
                completed.ref.invocation_count,
            )
            queue = (
                self._ordered_satisfied_entries[order_key]
                if order_key in self._ordered_satisfied_entries
                else OrderedSatisfiedEntryQueue()
            )
            if completed.HasField("satisfied_order"):
                self._highest_received_satisfied_orders[order_key] = max(
                    self._highest_received_satisfied_orders.get(order_key, 0),
                    completed.satisfied_order,
                )
            if completed_key not in queue.delivered:
                queue.enqueue(completed_key, result)
            elif completed_key not in queue.pending_keys:
                # Re-delivery of a satisfied entry that was already delivered (reconnect,
                # worker-status re-send, or a repeated wait on a node deduped by
                # child key). Its satisfied_order was released before anything
                # still queued, so handing it straight to a waiter keeps order.
                redelivered_future = self._pending_callbacks.get(completed_key)
                if redelivered_future is not None:
                    del self._pending_callbacks[completed_key]
                    if not redelivered_future.done():
                        redelivered_future.set_result(result)
            self._ordered_satisfied_entries[order_key] = queue
            self._deliver_ordered_satisfied_entries(order_key)
        elif response.HasField("eviction_ack"):
            eviction_ack = response.eviction_ack
            eviction_key = (
                eviction_ack.durable_task_external_id,
                eviction_ack.invocation_count,
            )
            if eviction_key in self._pending_eviction_acks:
                future = self._pending_eviction_acks.pop(eviction_key)
                if not future.done():
                    future.set_result(None)
        elif response.HasField("server_evict"):
            evict = response.server_evict
            logger.info(
                f"received server eviction notification for task {evict.durable_task_external_id} "
                f"invocation {evict.invocation_count}: {evict.reason}"
            )
            self.cleanup_task_state(
                evict.durable_task_external_id, evict.invocation_count
            )
            if self._on_server_evict is not None:
                self._on_server_evict(
                    evict.durable_task_external_id, evict.invocation_count
                )
        elif response.HasField("error"):
            error = response.error
            exc: Exception

            if (
                error.error_type
                == DurableTaskErrorType.DURABLE_TASK_ERROR_TYPE_NONDETERMINISM
            ):
                exc = NonDeterminismError(
                    task_external_id=error.ref.durable_task_external_id,
                    invocation_count=error.ref.invocation_count,
                    message=error.error_message,
                    node_id=error.ref.node_id,
                )
            else:
                ## fallthrough, this shouldn't happen unless we add an error type to the engine and the SDK
                ## hasn't been updated to handle it
                exc = Exception(
                    "Unspecified durable task error: "
                    + error.error_message
                    + f" (type: {error.error_type})"
                )

            event_key = (error.ref.durable_task_external_id, error.ref.invocation_count)
            self._invocations_with_unacknowledged_event.discard(event_key)
            if event_key in self._pending_event_acks:
                error_pending_ack_future = self._pending_event_acks.pop(event_key)
                if not error_pending_ack_future.done():
                    error_pending_ack_future.set_exception(exc)

            callback_key = (
                error.ref.durable_task_external_id,
                error.ref.invocation_count,
                error.ref.branch_id,
                error.ref.node_id,
            )

            if callback_key in self._pending_callbacks:
                error_pending_callback_future = self._pending_callbacks.pop(
                    callback_key
                )
                if not error_pending_callback_future.done():
                    error_pending_callback_future.set_exception(exc)

            error_eviction_key: PendingEvictionAck = (
                error.ref.durable_task_external_id,
                error.ref.invocation_count,
            )
            if error_eviction_key in self._pending_eviction_acks:
                eviction_future = self._pending_eviction_acks.pop(error_eviction_key)
                if not eviction_future.done():
                    eviction_future.set_exception(exc)

    async def _register_worker(self) -> None:
        if self._request_queue is None or self._worker_id is None:
            raise RuntimeError("Client not started")

        request = DurableTaskRequest(
            register_worker=DurableTaskRequestRegisterWorker(worker_id=self._worker_id)
        )
        await self._request_queue.put(request)

    _EVENT_ACK_TIMEOUT_S = 60.0

    async def _await_event_ack(
        self,
        key: PendingEventAck,
        future: asyncio.Future[DurableTaskEventAck],
    ) -> DurableTaskEventAck:
        self._invocations_with_unacknowledged_event.add(key)

        try:
            ack = await asyncio.wait_for(future, timeout=self._EVENT_ACK_TIMEOUT_S)
        except TimeoutError as err:
            if self._pending_event_acks.get(key) is future:
                self._pending_event_acks.pop(key, None)
            raise TimeoutError(
                f"Timed out after {self._EVENT_ACK_TIMEOUT_S:.0f}s waiting for a durable event ack "
                f"for task {key[0]} invocation {key[1]}. The request may have been lost on the "
                "durable stream; failing the attempt so it can be retried."
            ) from err

        self._invocations_with_unacknowledged_event.discard(key)

        return ack

    async def _send_run_children_event(
        self,
        durable_task_external_id: str,
        invocation_count: int,
        event: RunChildrenEvent,
    ) -> DurableTaskEventRunAck:
        trigger_opts_list = [
            self.admin_client._create_workflow_run_request(
                workflow_name=child.workflow_name,
                input=child.input,
                options=child.run_workflow_opts,
            )
            for child in event.children
        ]

        if self._request_queue is None:
            raise RuntimeError("Client not started")

        all_run_entries: list[DurableTaskRunAckEntry] = []
        key = (durable_task_external_id, invocation_count)

        for chunk in self.admin_client.chunk_workflow_runs(trigger_opts_list, 100):
            future: asyncio.Future[DurableTaskEventAck] = asyncio.Future()
            self._pending_event_acks[key] = future

            trigger_req = DurableTaskTriggerRunsRequest(
                durable_task_external_id=durable_task_external_id,
                invocation_count=invocation_count,
                trigger_opts=chunk,
            )
            await self._request_queue.put(DurableTaskRequest(trigger_runs=trigger_req))

            chunk_ack = await self._await_event_ack(key, future)
            if not isinstance(chunk_ack, DurableTaskEventRunAck):
                raise TypeError(f"Expected run ack, got {type(chunk_ack).__name__}")

            all_run_entries.extend(chunk_ack.run_entries)

        return DurableTaskEventRunAck(
            invocation_count=invocation_count,
            durable_task_external_id=durable_task_external_id,
            run_entries=all_run_entries,
        )

    async def send_event(
        self,
        durable_task_external_id: str,
        invocation_count: int,
        event: DurableTaskSendEvent,
    ) -> DurableTaskEventAck:
        if self._request_queue is None:
            raise RuntimeError("Client not started")

        if (
            durable_task_external_id,
            invocation_count,
        ) in self._invocations_with_unacknowledged_event:
            raise RuntimeError(
                f"Cannot record another durable event for task {durable_task_external_id} "
                f"invocation {invocation_count}, because an earlier one was never acknowledged "
                "by the engine. Let the task fail so it can be retried."
            )

        if isinstance(event, RunChildrenEvent):
            return await self._send_run_children_event(
                durable_task_external_id=durable_task_external_id,
                invocation_count=invocation_count,
                event=event,
            )

        key = (durable_task_external_id, invocation_count)
        future: asyncio.Future[DurableTaskEventAck] = asyncio.Future()
        self._pending_event_acks[key] = future

        request: DurableTaskRequest

        match event:
            case WaitForEvent():
                wait_req = DurableTaskWaitForRequest(
                    durable_task_external_id=durable_task_external_id,
                    invocation_count=invocation_count,
                    wait_for_conditions=event.wait_for_conditions,
                    label=event.label,
                )

                request = DurableTaskRequest(wait_for=wait_req)
            case MemoEvent():
                memo_req = DurableTaskMemoRequest(
                    durable_task_external_id=durable_task_external_id,
                    invocation_count=invocation_count,
                    key=event.memo_key,
                )

                if event.result is not None:
                    memo_req.payload = event.result.encode("utf-8")

                request = DurableTaskRequest(memo=memo_req)
            case _ as unreachable:
                assert_never(unreachable)

        await self._request_queue.put(request)

        return await self._await_event_ack(key, future)

    def _deliver_ordered_satisfied_entries(self, order_key: InvocationKey) -> None:
        """Hand queued satisfied entries to their waiters strictly in delivery order.

        Stops at the first entry whose waiter has not registered yet:
        releasing a later entry first would resume its coroutine ahead of
        the recorded order and diverge the re-emitted event sequence.
        """
        if order_key not in self._ordered_satisfied_entries:
            return

        queue = self._ordered_satisfied_entries[order_key]

        while queue.pending:
            head_key, result = queue.pending[0]
            future = self._pending_callbacks.get(head_key)
            if future is None:
                break

            queue.dequeue_head()
            del self._pending_callbacks[head_key]
            if not future.done():
                future.set_result(result)

    ## we need this so that a memo or an un-awaited child that is satisfied before a wait doesn't cause a hang / deadlock
    def consume_callback_without_blocking(
        self,
        durable_task_external_id: str,
        invocation_count: int,
        branch_id: int,
        node_id: int,
    ) -> None:
        key = (durable_task_external_id, invocation_count, branch_id, node_id)
        if key in self._pending_callbacks:
            return

        future: asyncio.Future[DurableTaskEventLogEntryResult] = asyncio.Future()
        future.add_done_callback(_swallow_future_result)
        self._pending_callbacks[key] = future
        self._register_waiting_key(key)
        self._deliver_ordered_satisfied_entries(
            (durable_task_external_id, invocation_count)
        )

    async def wait_for_callback(
        self,
        durable_task_external_id: str,
        invocation_count: int,
        branch_id: int,
        node_id: int,
    ) -> DurableTaskEventLogEntryResult:
        key = (durable_task_external_id, invocation_count, branch_id, node_id)

        if key in self._pending_callbacks:
            return await self._pending_callbacks[key]

        future: asyncio.Future[DurableTaskEventLogEntryResult] = asyncio.Future()
        self._pending_callbacks[key] = future
        self._register_waiting_key(key)
        self._deliver_ordered_satisfied_entries(
            (durable_task_external_id, invocation_count)
        )
        if not future.done():
            self._schedule_worker_status_send()
        return await future

    def cleanup_task_state(
        self, durable_task_external_id: str, invocation_count: int
    ) -> None:
        """Remove pending callbacks, acks, and buffered satisfied entries for old invocations of a task."""
        stale_cb_keys = [
            k
            for k in self._pending_callbacks
            if k[0] == durable_task_external_id and k[1] <= invocation_count
        ]
        for k in stale_cb_keys:
            fut = self._pending_callbacks.pop(k)
            if not fut.done():
                fut.cancel()

        stale_ack_keys = [
            ak
            for ak in self._pending_event_acks
            if ak[0] == durable_task_external_id and ak[1] <= invocation_count
        ]
        for ak in stale_ack_keys:
            ack_fut = self._pending_event_acks.pop(ak)
            if not ack_fut.done():
                ack_fut.cancel()

        stale_order_keys = [
            ok
            for ok in self._ordered_satisfied_entries
            if ok[0] == durable_task_external_id and ok[1] <= invocation_count
        ]
        for ok in stale_order_keys:
            del self._ordered_satisfied_entries[ok]

        stale_received_order_keys = [
            ok
            for ok in self._highest_received_satisfied_orders
            if ok[0] == durable_task_external_id and ok[1] <= invocation_count
        ]
        for ok in stale_received_order_keys:
            del self._highest_received_satisfied_orders[ok]

        self._invocations_with_unacknowledged_event = {
            key
            for key in self._invocations_with_unacknowledged_event
            if key[0] != durable_task_external_id or key[1] > invocation_count
        }

    _EVICTION_ACK_TIMEOUT_S = 30.0

    async def send_evict_invocation(
        self,
        durable_task_external_id: str,
        invocation_count: int,
        reason: str | None = None,
    ) -> None:
        """Send an eviction request to the server and wait for acknowledgement."""
        if self._request_queue is None:
            raise RuntimeError("Client not started")

        eviction_key: PendingEvictionAck = (
            durable_task_external_id,
            invocation_count,
        )
        ack_future: asyncio.Future[None] = asyncio.Future()
        self._pending_eviction_acks[eviction_key] = ack_future

        req = DurableTaskEvictInvocationRequest(
            durable_task_external_id=durable_task_external_id,
            invocation_count=invocation_count,
        )
        if reason is not None:
            req.reason = reason

        request = DurableTaskRequest(evict_invocation=req)
        await self._request_queue.put(request)

        try:
            await asyncio.wait_for(ack_future, timeout=self._EVICTION_ACK_TIMEOUT_S)
        except TimeoutError as err:
            self._pending_eviction_acks.pop(eviction_key, None)
            raise TimeoutError(
                f"Eviction ack timed out after {self._EVICTION_ACK_TIMEOUT_S:.0f}s "
                f"for task {durable_task_external_id} invocation {invocation_count}"
            ) from err

    async def send_memo_completed_notification(
        self,
        durable_task_external_id: str,
        node_id: int,
        branch_id: int,
        invocation_count: int,
        memo_key: bytes,
        memo_result_payload: bytes | None,
    ) -> None:
        if self._request_queue is None:
            raise RuntimeError("Client not started")

        await self._request_queue.put(
            DurableTaskRequest(
                complete_memo=DurableTaskCompleteMemoRequest(
                    ref=DurableEventLogEntryRef(
                        durable_task_external_id=durable_task_external_id,
                        node_id=node_id,
                        invocation_count=invocation_count,
                        branch_id=branch_id,
                    ),
                    memo_key=memo_key,
                    payload=memo_result_payload,
                )
            )
        )
