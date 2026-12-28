from uuid import uuid4

import pytest

from examples.bug_tests.durable_detached_child_replay.worker import (
    reads_detached_child_result,
)
from examples.test_utils import wait_for_run_details
from hatchet_sdk import Hatchet


@pytest.mark.timeout(60, func_only=True)
@pytest.mark.asyncio(loop_scope="session")
async def test_replayed_child_does_not_change_the_result_its_parent_saw(
    hatchet: Hatchet,
) -> None:
    metadata = {"test_run_id": str(uuid4())}
    ref = await reads_detached_child_result.aio_run(
        wait_for_result=False, additional_metadata=metadata
    )

    await wait_for_run_details(
        hatchet,
        ref.workflow_run_id,
        lambda details: any(t.is_evicted for t in details.task_runs.values()),
        description="to be evicted",
        interval=0.2,
    )

    runs = await hatchet.runs.aio_list(additional_metadata=metadata)
    child_run_id = next(
        run.workflow_run_id
        for run in runs
        if run.workflow_run_id != ref.workflow_run_id
    )
    await hatchet.runs.aio_replay(child_run_id)
    await wait_for_run_details(
        hatchet,
        child_run_id,
        lambda details: any(
            t.output == {"retry_count": 1} for t in details.task_runs.values()
        ),
        description="to finish its replay",
        interval=0.2,
    )

    result = await ref.aio_result()

    assert result.invocation_count > 1
    assert result.child_run_id == child_run_id
    assert result.child_retry_count == 0
