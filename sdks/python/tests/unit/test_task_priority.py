"""Pure unit tests for task-level priority serialization. No engine required."""

import base64
import json
from typing import Any, cast

import pytest

from hatchet_sdk import Context, Hatchet
from hatchet_sdk.config import ClientConfig


def _fake_hatchet() -> Hatchet:
    """A Hatchet instance whose client config satisfies the JWT validation offline."""

    def b64(raw: bytes) -> str:
        return base64.urlsafe_b64encode(raw).decode().rstrip("=")

    header = b64(json.dumps({"alg": "HS256", "typ": "JWT"}).encode())
    payload = b64(
        json.dumps(
            {
                "sub": "00000000-0000-0000-0000-000000000000",
                "server_url": "http://localhost:3000",
                "grpc_broadcast_address": "localhost:6000",
            }
        ).encode()
    )

    return Hatchet(ClientConfig(token=f"{header}.{payload}.c2ln"))


def test_workflow_task_priorities() -> None:
    hatchet = _fake_hatchet()
    wf = hatchet.workflow(name="prio-wf", default_priority="MEDIUM")

    @wf.task(priority="HIGH")
    def high_task(input: None, ctx: Context) -> None:
        return None

    @wf.task(priority="LOW")
    def low_task(input: None, ctx: Context) -> None:
        return None

    @wf.task()
    def plain_task(input: None, ctx: Context) -> None:
        return None

    @wf.durable_task(priority="HIGH")
    async def durable_high(input: None, ctx: Context) -> None:
        return None

    @wf.on_failure_task(priority="LOW")
    def on_failure(input: None, ctx: Context) -> None:
        return None

    @wf.on_success_task(priority="HIGH")
    def on_success(input: None, ctx: Context) -> None:
        return None

    proto = wf._to_proto()

    assert proto.HasField("default_priority")
    assert proto.default_priority == 2

    by_id = {task.readable_id: task for task in proto.tasks}

    assert by_id["high_task"].HasField("priority")
    assert by_id["high_task"].priority == 3

    assert by_id["low_task"].HasField("priority")
    assert by_id["low_task"].priority == 1

    assert not by_id["plain_task"].HasField("priority")

    assert by_id["durable_high"].priority == 3

    assert proto.HasField("on_failure_task")
    assert proto.on_failure_task.priority == 1

    # on-success tasks are appended to the tasks list rather than a dedicated field
    success = [
        task for task in proto.tasks if task.readable_id == "on_success-on-success"
    ]
    assert success
    assert success[0].HasField("priority")
    assert success[0].priority == 3


def test_standalone_task_without_priority_added_to_workflow() -> None:
    hatchet = _fake_hatchet()

    @hatchet.task()
    def standalone(input: None, ctx: Context) -> None:
        return None

    wf = hatchet.workflow(name="wf-2", default_priority="HIGH")
    wf.add_task(standalone)

    proto = wf._to_proto()
    added = [task for task in proto.tasks if task.readable_id == "standalone"]
    assert added
    assert not added[0].HasField("priority")

    # the standalone workflow itself still defaults to LOW (1)
    standalone_proto = standalone._workflow._to_proto()
    assert standalone_proto.HasField("default_priority")
    assert standalone_proto.default_priority == 1


def test_standalone_task_with_priority_added_to_workflow() -> None:
    hatchet = _fake_hatchet()

    @hatchet.task(default_priority="HIGH")
    def standalone_high(input: None, ctx: Context) -> None:
        return None

    wf = hatchet.workflow(name="wf-3", default_priority="LOW")
    wf.add_task(standalone_high)

    proto = wf._to_proto()
    added = [task for task in proto.tasks if task.readable_id == "standalone_high"]
    assert added
    assert added[0].HasField("priority")
    assert added[0].priority == 3


def test_invalid_priority_raises_on_serialization() -> None:
    hatchet = _fake_hatchet()
    wf = hatchet.workflow(name="wf-4")

    @wf.task(priority=cast("Any", "INVALID"))
    def bad_task(input: None, ctx: Context) -> None:
        return None

    with pytest.raises(ValueError, match="must be one of"):
        bad_task._to_proto("service")


def test_batch_task_priority() -> None:
    hatchet = _fake_hatchet()
    wf = hatchet.workflow(name="wf-5")

    @wf.batch_task(batch_max_size=2, priority="HIGH")
    def batched(tasks: dict[Any, None], ctx: Context) -> dict[Any, None]:
        return tasks

    proto = wf._to_proto()
    added = [task for task in proto.tasks if task.readable_id == "batched"]
    assert added
    assert added[0].HasField("priority")
    assert added[0].priority == 3


def test_mock_context_reflects_task_and_workflow_priority() -> None:
    hatchet = _fake_hatchet()
    wf = hatchet.workflow(name="wf-6", default_priority="MEDIUM")

    @wf.task(priority="HIGH")
    def high_task(input: None, ctx: Context) -> None:
        return None

    @wf.task()
    def plain_task(input: None, ctx: Context) -> None:
        return None

    # mock_run / aio_mock_run build their context through this same path
    assert high_task._create_mock_context(None).priority == "HIGH"
    assert plain_task._create_mock_context(None).priority == "MEDIUM"
