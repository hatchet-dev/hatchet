from __future__ import annotations

import asyncio
import logging
import time
from types import SimpleNamespace
from typing import TYPE_CHECKING, cast

import grpc
import pytest
import tenacity

from hatchet_sdk.config import ClientConfig, TenacityConfig
from hatchet_sdk.contracts.events_pb2 import (
    BulkPutLogRequest,
    BulkPutLogResponse,
    PutLogRequest,
    PutLogResponse,
)
from hatchet_sdk.features.events import EventClient
from hatchet_sdk.runnables.contextvars import (
    ctx_task_retry_count,
    ctx_task_run_external_id,
)
from hatchet_sdk.utils.typing import STOP_LOOP, LogLevel
from hatchet_sdk.worker.runner.utils.capture_logs import (
    MAX_LOG_BATCH_BYTES,
    MAX_LOG_BATCH_LINES,
    AsyncLogSender,
    LogForwardingHandler,
    LogRecord,
)

if TYPE_CHECKING:
    from google.protobuf.timestamp_pb2 import Timestamp

    from hatchet_sdk.contracts.events_pb2_grpc import EventsServiceStub


class FakeEventClient:
    def __init__(self, log_queue_size: int = 10) -> None:
        self.client_config = SimpleNamespace(log_queue_size=log_queue_size)
        self.batches: list[list[PutLogRequest]] = []

    def _log_request(
        self,
        message: str,
        task_run_external_id: str,
        level: LogLevel | None = None,
        task_retry_count: int | None = None,
        created_at: Timestamp | None = None,
    ) -> PutLogRequest:
        return PutLogRequest(
            task_run_external_id=task_run_external_id,
            message=message,
            created_at=created_at,
        )

    def _log_batch(self, requests: list[PutLogRequest]) -> None:
        self.batches.append(requests)


def _record(message: str) -> LogRecord:
    return LogRecord(
        message=message,
        task_run_external_id="step-run-id",
        level=LogLevel.INFO,
        task_retry_count=0,
    )


async def test_log_forwarding_handler_enqueues_correct_record() -> None:
    event_client = FakeEventClient()
    log_sender = AsyncLogSender(cast("EventClient", event_client))

    target_logger = logging.getLogger("capture-log-test")
    previous_level = target_logger.level
    target_logger.setLevel(logging.INFO)

    handler = LogForwardingHandler(log_sender)
    target_logger.addHandler(handler)

    step_token = ctx_task_run_external_id.set("step-run-id")
    retry_token = ctx_task_retry_count.set(2)

    try:

        def log_from_worker_thread() -> None:
            logging.getLogger("capture-log-test").info("hello from worker thread")

        await asyncio.to_thread(log_from_worker_thread)

        record = log_sender.q.get()
        assert isinstance(record, LogRecord)
        assert record.message == "hello from worker thread"
        assert record.task_run_external_id == "step-run-id"
        assert record.level == LogLevel.INFO
        assert record.task_retry_count == 2
    finally:
        ctx_task_run_external_id.reset(step_token)
        ctx_task_retry_count.reset(retry_token)
        target_logger.removeHandler(handler)
        target_logger.setLevel(previous_level)


def test_publish_drops_records_once_queue_is_full() -> None:
    event_client = FakeEventClient()
    log_sender = AsyncLogSender(cast("EventClient", event_client))
    log_queue_size = event_client.client_config.log_queue_size

    for index in range(log_queue_size + 5):
        log_sender.publish(
            LogRecord(
                message=f"message-{index}",
                task_run_external_id="step-run-id",
                level=LogLevel.INFO,
                task_retry_count=0,
            )
        )

    queued_messages = [
        cast("LogRecord", log_sender.q.get_nowait()).message
        for _ in range(log_sender.q.qsize())
    ]

    assert queued_messages == [f"message-{index}" for index in range(log_queue_size)]


def test_dropped_log_warning_does_not_recurse_when_sdk_logger_is_captured() -> None:
    event_client = FakeEventClient()
    event_client.client_config.log_queue_size = 1
    log_sender = AsyncLogSender(cast("EventClient", event_client))

    sdk_logger = logging.getLogger("hatchet")
    handler = LogForwardingHandler(log_sender)
    sdk_logger.addHandler(handler)
    step_token = ctx_task_run_external_id.set("step-run-id")

    try:
        for index in range(3):
            sdk_logger.info("message-%d", index)
    finally:
        ctx_task_run_external_id.reset(step_token)
        sdk_logger.removeHandler(handler)

    assert log_sender.q.qsize() == 1


def test_records_are_stamped_when_logged() -> None:
    before = time.time()
    record = _record("hello")
    after = time.time()

    assert before - 1 <= record.created_at.ToSeconds() <= after


def test_consume_sends_queued_lines_in_batches() -> None:
    event_client = FakeEventClient(log_queue_size=1000)
    log_sender = AsyncLogSender(cast("EventClient", event_client))

    records = [_record(f"message-{index}") for index in range(250)]
    for record in records:
        log_sender.publish(record)
    log_sender.publish(STOP_LOOP)

    log_sender._consume()

    assert [len(batch) for batch in event_client.batches] == [
        MAX_LOG_BATCH_LINES,
        MAX_LOG_BATCH_LINES,
        50,
    ]

    sent = [request for batch in event_client.batches for request in batch]
    assert [request.message for request in sent] == [r.message for r in records]
    assert [request.created_at for request in sent] == [r.created_at for r in records]


def test_consume_keeps_batches_within_the_byte_budget() -> None:
    event_client = FakeEventClient()
    log_sender = AsyncLogSender(cast("EventClient", event_client))

    ## two of these fit the byte budget, a third does not
    message = "x" * (MAX_LOG_BATCH_BYTES // 3)
    oversized = "y" * (MAX_LOG_BATCH_BYTES + 1)

    for text in [message, message, message, oversized, "small"]:
        log_sender.publish(_record(text))
    log_sender.publish(STOP_LOOP)

    log_sender._consume()

    assert [[r.message[0] for r in batch] for batch in event_client.batches] == [
        ["x", "x"],
        ["x"],
        ["y"],
        ["s"],
    ]


class _RpcError(grpc.RpcError):
    def __init__(self, code: grpc.StatusCode) -> None:
        self._code = code

    def code(self) -> grpc.StatusCode:
        return self._code


class _FakeEventsStub:
    def __init__(self, bulk_error: grpc.StatusCode | None = None) -> None:
        self.bulk_error = bulk_error
        self.bulk_requests: list[BulkPutLogRequest] = []
        self.put_requests: list[PutLogRequest] = []

    def BulkPutLog(  # noqa: N802
        self, request: BulkPutLogRequest, metadata: object = None
    ) -> BulkPutLogResponse:
        self.bulk_requests.append(request)

        if self.bulk_error is not None:
            raise _RpcError(self.bulk_error)

        return BulkPutLogResponse()

    def PutLog(  # noqa: N802
        self, request: PutLogRequest, metadata: object = None
    ) -> PutLogResponse:
        self.put_requests.append(request)
        return PutLogResponse()


def _event_client(stub: _FakeEventsStub) -> EventClient:
    client = EventClient.__new__(EventClient)
    client.client_config = ClientConfig.model_construct(
        tenant_id="tenant",
        token="token",
        namespace="",
        server_url="http://localhost",
        host_port="localhost:7070",
        tenacity=TenacityConfig(max_attempts=3, wait=tenacity.wait_none),
    )
    client._token = "token"
    client._client = cast("EventsServiceStub", stub)
    client._bulk_put_log_unsupported = False

    return client


def _requests(*messages: str) -> list[PutLogRequest]:
    return [
        PutLogRequest(task_run_external_id="step-run-id", message=m) for m in messages
    ]


def test_log_batch_sends_one_bulk_request() -> None:
    stub = _FakeEventsStub()
    client = _event_client(stub)

    client._log_batch(_requests("a", "b"))

    assert [[r.message for r in b.logs] for b in stub.bulk_requests] == [["a", "b"]]
    assert stub.put_requests == []


def test_log_batch_falls_back_to_put_log_once_bulk_is_unimplemented() -> None:
    stub = _FakeEventsStub(bulk_error=grpc.StatusCode.UNIMPLEMENTED)
    client = _event_client(stub)

    client._log_batch(_requests("a", "b"))
    client._log_batch(_requests("c"))

    assert len(stub.bulk_requests) == 1, "the engine is asked once"
    assert [r.message for r in stub.put_requests] == ["a", "b", "c"]


def test_log_batch_raises_other_errors_without_falling_back() -> None:
    stub = _FakeEventsStub(bulk_error=grpc.StatusCode.INVALID_ARGUMENT)
    client = _event_client(stub)

    with pytest.raises(_RpcError) as raised:
        client._log_batch(_requests("a"))

    assert raised.value.code() == grpc.StatusCode.INVALID_ARGUMENT

    assert stub.put_requests == []
    assert client._bulk_put_log_unsupported is False
