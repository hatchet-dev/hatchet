import pytest

from examples.bug_tests.durable_replay_child_input_key_order.worker import (
    durable_replay_child_input_key_order,
)
from examples.test_utils import poll_until, wait_for_replay
from hatchet_sdk import Hatchet


@pytest.mark.asyncio(loop_scope="session")
async def test_replay_passing_child_result_with_reordered_keys_to_next_child(
    hatchet: Hatchet,
) -> None:
    ref = await durable_replay_child_input_key_order.aio_run(wait_for_result=False)
    result = await ref.aio_result()

    assert result["first_keys"] == ["aaaa", "b"]

    await hatchet.runs.aio_replay(ref.workflow_run_id)
    await wait_for_replay(hatchet, ref.workflow_run_id)

    replayed = await poll_until(
        ref.aio_result,
        lambda result: result["first_keys"] == ["b", "aaaa"],
        description="the replayed attempt, which reads the first child's result back from jsonb",
    )

    assert replayed["second_keys"] == ["b", "aaaa"]
