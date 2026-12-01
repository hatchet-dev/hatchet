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
        name="dynamic-dag",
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

    saved = created.to_json()

    rebuilt = hatchet.dynamic_dag_from_json(
        saved,
        tasks=[dynamic_dag_greet, dynamic_dag_shout, dynamic_dag_skipped],
    )
    result = await rebuilt.aio_run(DynamicDagInput(name="Hatchet"))

    assert saved == rebuilt.to_json()
    assert rebuilt.get_task_output(result, dynamic_dag_greet).message == (
        "Hello, Hatchet!"
    )
    assert rebuilt.get_task_output(result, dynamic_dag_shout).message == (
        "HELLO, HATCHET!"
    )
    assert result[dynamic_dag_skipped._task.name] == {"skipped": True}
