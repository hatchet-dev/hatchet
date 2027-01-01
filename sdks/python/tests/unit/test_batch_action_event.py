from types import SimpleNamespace
from typing import cast
from uuid import uuid4

from hatchet_sdk.clients.dispatcher.dispatcher import DispatcherClient
from hatchet_sdk.config import ClientConfig
from hatchet_sdk.contracts.dispatcher_pb2 import (
    STEP_EVENT_TYPE_COMPLETED,
    BatchActionEvent,
)
from hatchet_sdk.runnables.action import (
    Action,
    ActionPayload,
    ActionType,
    BatchEventItem,
)
from hatchet_sdk.runnables.types import BatchMemberId


def _make_client() -> DispatcherClient:
    # The batch event builder does not read the config, so a stub keeps this
    # unit test free of any token or engine requirements.
    return DispatcherClient(cast("ClientConfig", SimpleNamespace(token="test")))


def _make_batch_action(retry_count: int) -> Action:
    return Action(
        worker_id=str(uuid4()),
        tenant_id=str(uuid4()),
        workflow_run_id=str(uuid4()),
        job_id=str(uuid4()),
        job_run_id=str(uuid4()),
        task_id=str(uuid4()),
        task_run_external_id=str(uuid4()),
        action_id="batch-action",
        action_type=ActionType.START_BATCH,
        retry_count=retry_count,
        action_payload=ActionPayload(),
        batch_id=str(uuid4()),
    )


def _make_items() -> list[BatchEventItem]:
    return [
        BatchEventItem(
            task_run_external_id=BatchMemberId(str(uuid4())),
            payload='{"ok": true}',
        ),
        BatchEventItem(
            task_run_external_id=BatchMemberId(str(uuid4())),
            payload='{"error": "boom"}',
            should_not_retry=True,
            retry_after_ms=1500,
        ),
    ]


def _round_tripped_items(action_retry_count: int) -> BatchActionEvent:
    event = _make_client()._build_batch_action_event(
        _make_batch_action(action_retry_count),
        STEP_EVENT_TYPE_COMPLETED,
        _make_items(),
    )

    # Serialize and parse so the assertions cover what the engine receives
    # on the wire, including proto field presence.
    parsed = BatchActionEvent()
    parsed.ParseFromString(event.SerializeToString())

    return parsed


def test_batch_action_event_items_leave_retry_count_unset() -> None:
    event = _round_tripped_items(action_retry_count=0)

    assert len(event.items) == 2
    for item in event.items:
        assert not item.HasField("retry_count")


def test_batch_action_event_items_do_not_inherit_batch_action_retry_count() -> None:
    event = _round_tripped_items(action_retry_count=3)

    assert len(event.items) == 2
    for item in event.items:
        assert not item.HasField("retry_count")


def test_batch_action_event_preserves_item_fields() -> None:
    items = _make_items()
    event = _make_client()._build_batch_action_event(
        _make_batch_action(action_retry_count=0),
        STEP_EVENT_TYPE_COMPLETED,
        items,
    )

    assert [item.task_run_external_id for item in event.items] == [
        item.task_run_external_id for item in items
    ]
    assert [item.event_payload for item in event.items] == [
        item.payload or "" for item in items
    ]
    assert event.items[0].should_not_retry is False
    assert not event.items[0].HasField("retry_after_ms")
    assert event.items[1].should_not_retry is True
    assert event.items[1].retry_after_ms == 1500
