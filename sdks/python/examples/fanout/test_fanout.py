import pytest

from examples.fanout.worker import ParentInput, parent_wf
from examples.test_utils import wait_for_child_runs
from hatchet_sdk import Hatchet


@pytest.mark.asyncio(loop_scope="session")
async def test_run(hatchet: Hatchet) -> None:
    result = await parent_wf.aio_run(ParentInput(n=2))

    assert len(result["spawn"]["results"]) == 2


@pytest.mark.asyncio(loop_scope="session")
async def test_additional_metadata_propagation(
    hatchet: Hatchet, test_run_id: str
) -> None:
    _, workflow_run_id = await parent_wf.aio_run(
        ParentInput(n=2),
        additional_metadata={"test_run_id": test_run_id},
        return_workflow_run_id=True,
    )

    runs = await wait_for_child_runs(
        hatchet,
        workflow_run_id,
        additional_metadata={"test_run_id": test_run_id},
    )

    assert runs

    """Assert that the additional metadata is propagated to the child runs."""
    for run in runs:
        assert run.additional_metadata
        assert run.additional_metadata["test_run_id"] == test_run_id

        assert run.children
        for child in run.children:
            assert child.additional_metadata
            assert child.additional_metadata["test_run_id"] == test_run_id
