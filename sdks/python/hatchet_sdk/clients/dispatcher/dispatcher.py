import platform
from importlib.metadata import version
from sys import version_info
from typing import TYPE_CHECKING, cast

import grpc.aio
import tenacity
from google.protobuf.timestamp_pb2 import Timestamp

from hatchet_sdk.clients.dispatcher.action_listener import ActionListener
from hatchet_sdk.clients.rest.tenacity_utils import tenacity_should_retry
from hatchet_sdk.config import ClientConfig, tenacity_before_sleep
from hatchet_sdk.connection import new_conn
from hatchet_sdk.contracts.dispatcher_pb2 import (
    SDKS,
    STEP_EVENT_TYPE_COMPLETED,
    STEP_EVENT_TYPE_FAILED,
    ActionEventResponse,
    BatchActionEvent,
    BatchActionEventItem,
    GetVersionRequest,
    OverridesData,
    RefreshTimeoutRequest,
    ReleaseSlotRequest,
    RuntimeInfo,
    StepActionEvent,
    StepActionEventType,
    UpsertWorkerLabelsRequest,
    WorkerLabels,
    WorkerRegisterRequest,
)
from hatchet_sdk.contracts.dispatcher_pb2_grpc import DispatcherStub
from hatchet_sdk.logger import logger
from hatchet_sdk.runnables.action import Action, BatchEventItem
from hatchet_sdk.types.labels import WorkerLabel
from hatchet_sdk.utils.api_auth import create_authorization_header

if TYPE_CHECKING:
    from hatchet_sdk.contracts.dispatcher_pb2_grpc import DispatcherAsyncStub

DEFAULT_REGISTER_TIMEOUT = 30


class DispatcherClient:
    def __init__(self, config: ClientConfig) -> None:
        self.token = config.token
        self.config = config

        ## IMPORTANT: This needs to be created lazily so we don't require
        ## an event loop to instantiate the client.
        self.aio_client: DispatcherAsyncStub | None = None
        self.aio_channel: grpc.aio.Channel | None = None
        self.client: DispatcherStub | None = None

    def _get_or_create_client(self) -> DispatcherStub:
        if self.client is None:
            conn = new_conn(self.config, False)
            self.client = DispatcherStub(conn)

        return self.client

    def _get_or_create_aio_client(self) -> "DispatcherAsyncStub":
        if self.aio_client is None:
            self.aio_channel = new_conn(self.config, True)
            self.aio_client = DispatcherStub(self.aio_channel)

        return self.aio_client

    async def get_action_listener(
        self,
        worker_name: str,
        services: list[str],
        actions: list[str],
        slot_config: dict[str, int],
        labels: list[WorkerLabel],
    ) -> ActionListener:
        aio_client = self._get_or_create_aio_client()

        proto_labels: dict[str, WorkerLabels] = {
            label.key: label.to_proto() for label in labels
        }
        for key, value in self.config.worker_preset_labels.items():
            proto_labels[key] = WorkerLabels(str_value=str(value))

        response = await aio_client.Register(
            WorkerRegisterRequest(
                worker_name=worker_name,
                actions=actions,
                services=services,
                labels=proto_labels,
                slot_config=slot_config,
                runtime_info=RuntimeInfo(
                    sdk_version=version("hatchet_sdk"),
                    language=SDKS.PYTHON,
                    language_version=f"{version_info.major}.{version_info.minor}.{version_info.micro}",
                    os=platform.system().lower(),
                ),
            ),
            timeout=DEFAULT_REGISTER_TIMEOUT,
            metadata=create_authorization_header(self.token),
        )

        return ActionListener(self.config, response.worker_id)

    @tenacity.retry(
        reraise=True,
        wait=tenacity.wait_exponential_jitter(initial=0.5, max=5),
        stop=tenacity.stop_after_attempt(3),
        before_sleep=tenacity_before_sleep,
        retry=tenacity.retry_if_exception(tenacity_should_retry),
    )
    def get_version(self) -> str | None:
        """Call GetVersion RPC. Returns the engine semantic version string,
        or ``None`` if the engine is too old to support GetVersion.

        Retries transient gRPC errors up to 3 times with exponential backoff.
        """
        client = self._get_or_create_client()

        try:
            response = client.GetVersion(
                GetVersionRequest(),
                timeout=DEFAULT_REGISTER_TIMEOUT,
                metadata=create_authorization_header(self.token),
            )
        except grpc.RpcError as e:
            if e.code() == grpc.StatusCode.UNIMPLEMENTED:
                return None
            raise

        return response.version

    @tenacity.retry(
        reraise=True,
        wait=tenacity.wait_exponential_jitter(initial=0.5, max=5),
        stop=tenacity.stop_after_attempt(3),
        before_sleep=tenacity_before_sleep,
        retry=tenacity.retry_if_exception(tenacity_should_retry),
    )
    async def aio_get_version(self) -> str | None:
        """Call GetVersion RPC. Returns the engine semantic version string,
        or ``None`` if the engine is too old to support GetVersion.

        Retries transient gRPC errors up to 3 times with exponential backoff.
        """
        aio_client = self._get_or_create_aio_client()

        try:
            response = await aio_client.GetVersion(
                GetVersionRequest(),
                timeout=DEFAULT_REGISTER_TIMEOUT,
                metadata=create_authorization_header(self.token),
            )
        except grpc.RpcError as e:
            if e.code() == grpc.StatusCode.UNIMPLEMENTED:
                return None
            raise

        return response.version

    async def send_task_action_event(
        self,
        action: Action,
        event_type: StepActionEventType,
        payload: str | None,
        should_not_retry: bool,
        retry_after_ms: int | None = None,
    ) -> ActionEventResponse | None:
        try:
            return await self._try_send_task_action_event(
                action, event_type, payload, should_not_retry, retry_after_ms
            )
        except Exception:
            was_completed = event_type == STEP_EVENT_TYPE_COMPLETED
            was_failed = event_type == STEP_EVENT_TYPE_FAILED

            message = f"failed to send task action event {event_type} for action {action.action_id}."

            if was_completed:
                message += "**IMPORTANT**: the task completed successfully on the worker, but the engine failed to receive the completed event."

            if was_failed:
                message += "**IMPORTANT**: the task failed, but the engine failed to receive the failed event."

            if was_completed or was_failed:
                message += "the engine will eventually consider the task timed out, and invoke any retries configured on the task."

            logger.exception(message)
            return None

    @tenacity.retry(
        reraise=True,
        wait=tenacity.wait_exponential_jitter(initial=0.5, max=10),
        stop=tenacity.stop_after_attempt(20),
        before_sleep=tenacity_before_sleep,
        retry=tenacity.retry_if_exception(tenacity_should_retry),
    )
    async def _try_send_task_action_event(
        self,
        action: Action,
        event_type: StepActionEventType,
        payload: str | None,
        should_not_retry: bool,
        retry_after_ms: int | None = None,
    ) -> ActionEventResponse:
        aio_client = self._get_or_create_aio_client()

        event_timestamp = Timestamp()
        event_timestamp.GetCurrentTime()

        event = StepActionEvent(
            worker_id=action.worker_id,
            job_id=action.job_id,
            job_run_id=action.job_run_id,
            task_id=action.task_id,
            task_run_external_id=action.task_run_external_id,
            action_id=action.action_id,
            event_timestamp=event_timestamp,
            event_type=event_type,
            event_payload=payload,
            retry_count=action.retry_count,
            should_not_retry=should_not_retry,
            retry_after_ms=retry_after_ms,
        )

        try:
            return await aio_client.SendStepActionEvent(
                event,
                metadata=create_authorization_header(self.token),
            )
        except grpc.aio.AioRpcError as e:
            if e.code() == grpc.StatusCode.UNAVAILABLE:
                # resetting the client if we get `UNAVAILABLE` to try making
                # a new connection on the next retry, to see if that helps recover
                old_channel, self.aio_channel = self.aio_channel, None
                self.aio_client = None
                if old_channel is not None:
                    await old_channel.close()
            raise

    def _build_batch_action_event(
        self,
        action: Action,
        event_type: StepActionEventType,
        items: list[BatchEventItem],
    ) -> BatchActionEvent:
        event_timestamp = Timestamp()
        event_timestamp.GetCurrentTime()

        # `retry_count` is intentionally left unset on each item: it is an
        # optional proto field, and the engine falls back to each task's
        # current retry count when it is unset. A START_BATCH action carries
        # no per-item attempt number (its member tasks may be on different
        # attempts), so setting one here would misreport the attempt for
        # any task that has been rerun.
        return BatchActionEvent(
            worker_id=action.worker_id,
            job_id=action.job_id,
            action_id=action.action_id,
            batch_id=action.batch_id,
            event_timestamp=event_timestamp,
            event_type=event_type,
            items=[
                BatchActionEventItem(
                    task_run_external_id=item.task_run_external_id,
                    event_payload=item.payload or "",
                    should_not_retry=item.should_not_retry,
                    retry_after_ms=item.retry_after_ms,
                )
                for item in items
            ],
        )

    @tenacity.retry(
        reraise=True,
        wait=tenacity.wait_exponential_jitter(initial=0.5, max=10),
        stop=tenacity.stop_after_attempt(20),
        before_sleep=tenacity_before_sleep,
        retry=tenacity.retry_if_exception(tenacity_should_retry),
    )
    def send_batch_action_event(
        self,
        action: Action,
        event_type: StepActionEventType,
        items: list[BatchEventItem],
    ) -> ActionEventResponse:
        client = self._get_or_create_client()
        event = self._build_batch_action_event(action, event_type, items)

        return client.SendBatchActionEvent(
            event,
            metadata=create_authorization_header(self.token),
        )

    async def aio_send_batch_action_event(
        self,
        action: Action,
        event_type: StepActionEventType,
        items: list[BatchEventItem],
    ) -> ActionEventResponse | None:
        try:
            return await self._try_aio_send_batch_action_event(
                action, event_type, items
            )
        except Exception:
            message = f"failed to send batch action event {event_type} for action {action.action_id}."

            if event_type == STEP_EVENT_TYPE_FAILED:
                message += "**IMPORTANT**: the batch failed, but the engine failed to receive the failed event. the engine will eventually consider the tasks timed out, and invoke any retries configured on the task."

            logger.exception(message)
            return None

    @tenacity.retry(
        reraise=True,
        wait=tenacity.wait_exponential_jitter(initial=0.5, max=10),
        stop=tenacity.stop_after_attempt(20),
        before_sleep=tenacity_before_sleep,
        retry=tenacity.retry_if_exception(tenacity_should_retry),
    )
    async def _try_aio_send_batch_action_event(
        self,
        action: Action,
        event_type: StepActionEventType,
        items: list[BatchEventItem],
    ) -> ActionEventResponse:
        aio_client = self._get_or_create_aio_client()
        event = self._build_batch_action_event(action, event_type, items)

        try:
            return await aio_client.SendBatchActionEvent(
                event,
                metadata=create_authorization_header(self.token),
            )
        except grpc.aio.AioRpcError as e:
            if e.code() == grpc.StatusCode.UNAVAILABLE:
                old_channel, self.aio_channel = self.aio_channel, None
                self.aio_client = None
                if old_channel is not None:
                    await old_channel.close()
            raise

    def put_overrides_data(self, data: OverridesData) -> ActionEventResponse:
        client = self._get_or_create_client()

        return cast(
            "ActionEventResponse",
            client.PutOverridesData(
                data,
                metadata=create_authorization_header(self.token),
            ),
        )

    def release_slot(self, task_run_external_id: str) -> None:
        client = self._get_or_create_client()

        client.ReleaseSlot(
            ReleaseSlotRequest(task_run_external_id=task_run_external_id),
            timeout=DEFAULT_REGISTER_TIMEOUT,
            metadata=create_authorization_header(self.token),
        )

    async def aio_release_slot(self, task_run_external_id: str) -> None:
        aio_client = self._get_or_create_aio_client()

        await aio_client.ReleaseSlot(
            ReleaseSlotRequest(task_run_external_id=task_run_external_id),
            timeout=DEFAULT_REGISTER_TIMEOUT,
            metadata=create_authorization_header(self.token),
        )

    def refresh_timeout(self, task_run_external_id: str, increment_by: str) -> None:
        client = self._get_or_create_client()

        client.RefreshTimeout(
            RefreshTimeoutRequest(
                task_run_external_id=task_run_external_id,
                increment_timeout_by=increment_by,
            ),
            timeout=DEFAULT_REGISTER_TIMEOUT,
            metadata=create_authorization_header(self.token),
        )

    def upsert_worker_labels(
        self, worker_id: str | None, labels: list[WorkerLabel]
    ) -> None:
        client = self._get_or_create_client()

        client.UpsertWorkerLabels(
            UpsertWorkerLabelsRequest(
                worker_id=worker_id,
                labels={label.key: label.to_proto() for label in labels},
            ),
            timeout=DEFAULT_REGISTER_TIMEOUT,
            metadata=create_authorization_header(self.token),
        )

    async def async_upsert_worker_labels(
        self,
        worker_id: str | None,
        labels: list[WorkerLabel],
    ) -> None:
        aio_client = self._get_or_create_aio_client()

        await aio_client.UpsertWorkerLabels(
            UpsertWorkerLabelsRequest(
                worker_id=worker_id,
                labels={label.key: label.to_proto() for label in labels},
            ),
            timeout=DEFAULT_REGISTER_TIMEOUT,
            metadata=create_authorization_header(self.token),
        )
