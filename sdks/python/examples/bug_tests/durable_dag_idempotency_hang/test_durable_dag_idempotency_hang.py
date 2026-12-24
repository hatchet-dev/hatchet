from uuid import uuid4

import pytest

from examples.bug_tests.durable_dag_idempotency_hang.worker import (
    IdempotencyHangPayload,
    durable_dag_idempotency_hang_bug_repro_wf,
    durable_dag_status_based_idempotency_wf,
)
from hatchet_sdk import Hatchet


@pytest.mark.timeout(5, func_only=True)
@pytest.mark.asyncio(loop_scope="session")
async def test_durable_idempotency_hang(hatchet: Hatchet, test_run_id: str) -> None:

    result = await durable_dag_idempotency_hang_bug_repro_wf.aio_run(
        wait_for_result=True,
        input=IdempotencyHangPayload(key=test_run_id),
        additional_metadata={"test_run_id": test_run_id},
    )

    assert set(result.keys()) == {
        t.name for t in durable_dag_idempotency_hang_bug_repro_wf.tasks
    }


@pytest.mark.timeout(5, func_only=True)
@pytest.mark.asyncio(loop_scope="session")
async def test_durable_dag_status_based_idempotency_key_is_released_on_completion(
    hatchet: Hatchet,
) -> None:
    workflow_input = IdempotencyHangPayload(key=str(uuid4()))

    first_result, first_run_id = await durable_dag_status_based_idempotency_wf.aio_run(
        workflow_input,
        return_workflow_run_id=True,
    )

    second_result, second_run_id = (
        await durable_dag_status_based_idempotency_wf.aio_run(
            workflow_input,
            return_workflow_run_id=True,
        )
    )

    assert first_run_id != second_run_id
    assert first_result == second_result
