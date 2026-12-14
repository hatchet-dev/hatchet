from uuid import uuid4

import pytest

from examples.dynamic_dag.worker import (
    DynamicDagInput,
    dynamic_dag_greet,
    dynamic_dag_shout,
    dynamic_dag_skipped,
)
from hatchet_sdk import DynamicDagTask, Hatchet, ParentCondition


@pytest.mark.asyncio(loop_scope="session")
async def test_dynamic_dag(hatchet: Hatchet) -> None:
    dag = hatchet.dynamic_dag(
        name=f"dynamic-dag-{uuid4()}",
        tasks=[
            DynamicDagTask(dynamic_dag_greet),
            DynamicDagTask(dynamic_dag_shout, parents=[dynamic_dag_greet]),
            DynamicDagTask(
                dynamic_dag_skipped,
                parents=[dynamic_dag_greet],
                skip_if=[
                    ParentCondition(
                        parent=dynamic_dag_greet, expression="output.message != ''"
                    )
                ],
            ),
        ],
    )
    created = await dag.aio_create()

    recreated = await dag.aio_create()
    assert recreated.workflow_id == created.workflow_id

    assert created.workflow_id is not None

    tasks = [dynamic_dag_greet, dynamic_dag_shout, dynamic_dag_skipped]
    fetched = await hatchet.dynamic_dags.aio_get(created.workflow_id, tasks=tasks)
    rebuilt = hatchet.dynamic_dags.from_json(created.to_json(), tasks=tasks)

    assert fetched.workflow_id == created.workflow_id
    assert fetched.name == created.name
    assert rebuilt.to_json() == created.to_json()

    result = await rebuilt.aio_run(DynamicDagInput(name="Hatchet"))

    assert rebuilt.get_task_output(result, dynamic_dag_greet).message == (
        "Hello, Hatchet!"
    )
    assert rebuilt.get_task_output(result, dynamic_dag_shout).message == (
        "HELLO, HATCHET!"
    )
    assert result[dynamic_dag_skipped._task.name] == {"skipped": True}
