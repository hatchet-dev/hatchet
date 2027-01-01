"""Regression tests for the retry_count attached to batch action events.

The engine does not tell workers which attempt it is starting when it assigns a
START_BATCH action, so a batch rerun (e.g. after a worker dies mid-batch)
carries a batch-level retry_count which does not match the members' current
attempts. The Python SDK used to report that batch-level retry_count on every
item, causing the engine to ignore results for rerun batches (GH-5892). Batch
action event items must therefore leave `retry_count` unset so the engine falls
back to each task's current attempt, which is what the Go, TypeScript and Ruby
SDKs already do.
"""

from uuid import uuid4

from hatchet_sdk.clients.dispatcher.dispatcher import DispatcherClient
from hatchet_sdk.contracts.dispatcher_pb2 import STEP_EVENT_TYPE_COMPLETED
from hatchet_sdk.runnables.action import Action, ActionPayload, ActionType, BatchEventItem, BatchMemberId


def _make_batch_action(retry_count: int) -> Action:
    return Action(
        worker_id=str(uuid4()),
        tenant_id=str(uuid4()),
        workflow_run_id=str(uuid4()),
        job_id=str(uuid4()),
        job_name="job-name",
        job_run_id=str(uuid4()),
        task_id=str(uuid4()),
        task_run_external_id=str(uuid4()),
        action_id="batch-action",
        action_type=ActionType.START_BATCH,
        retry_count=retry_count,
        action_payload=ActionPayload(),
        batch_id="batch-id",
    )


def test_batch_action_event_items_do_not_set_retry_count() -> None:
    action = _make_batch_action(retry_count=1)
    items = [
        BatchEventItem(task_run_external_id=BatchMemberId(f"member-{index}"))
        for index in range(2)
    ]

    event = DispatcherClient._build_batch_action_event(
        None, action, STEP_EVENT_TYPE_COMPLETED, items
    )

    assert len(event.items) == 2
    for item in event.items:
        assert item.task_run_external_id.startswith("member-")
        assert not item.HasField("retry_count")


def test_batch_action_event_keeps_other_item_fields() -> None:
    action = _make_batch_action(retry_count=0)
    items = [
        BatchEventItem(
            task_run_external_id=BatchMemberId("member-0"),
            payload='{"ok": true}',
            should_not_retry=True,
            retry_after_ms=1234,
        )
    ]

    event = DispatcherClient._build_batch_action_event(
        None, action, STEP_EVENT_TYPE_COMPLETED, items
    )

    assert len(event.items) == 1
    item = event.items[0]
    assert item.event_payload == '{"ok": true}'
    assert item.HasField("should_not_retry")
    assert item.should_not_retry is True
    assert item.retry_after_ms == 1234
    assert event.worker_id == action.worker_id
    assert event.job_id == action.job_id
    assert event.action_id == action.action_id
    assert event.batch_id == action.batch_id
