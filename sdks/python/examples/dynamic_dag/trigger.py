import asyncio

from examples.dynamic_dag.worker import (
    DynamicDagInput,
    dynamic_dag_greet,
    dynamic_dag_shout,
    dynamic_dag_skipped,
    hatchet,
)
from hatchet_sdk import DynamicDagTask, ParentCondition


async def main() -> None:
    # > Build a dynamic DAG
    dag = hatchet.dynamic_dag(
        name="greeting-dag",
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
    # !!

    # > Create the DAG
    created = await dag.aio_create()
    # !!

    # > Save and rebuild the DAG
    saved = created.to_json()

    rebuilt = hatchet.dynamic_dags.from_json(
        saved, tasks=[dynamic_dag_greet, dynamic_dag_shout, dynamic_dag_skipped]
    )
    # !!

    # > Run the DAG
    result = await rebuilt.aio_run(DynamicDagInput(name="Hatchet"))

    greeting = rebuilt.get_task_output(result, dynamic_dag_greet)
    # !!

    print(greeting.message)


if __name__ == "__main__":
    asyncio.run(main())
