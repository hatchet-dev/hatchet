import pytest

from examples.simple.worker import simple, simple_durable
from hatchet_sdk.runnables.workflow import Standalone


@pytest.mark.parametrize("task", [simple, simple_durable])
@pytest.mark.asyncio(loop_scope="session")
async def test_simple_workflow_running_options(
    task: Standalone[None, dict[str, str]],
) -> None:
    x1 = task.run()
    x2 = await task.aio_run()

    x3 = task.run_many([task.create_bulk_run_item()])[0]
    x4 = (await task.aio_run_many([task.create_bulk_run_item()]))[0]

    x5 = task.run(wait_for_result=False).result()
    x6 = (await task.aio_run(wait_for_result=False)).result()
    x7 = next(
        x.result()
        for x in task.run_many([task.create_bulk_run_item()], wait_for_result=False)
    )
    x8 = next(
        x.result()
        for x in await task.aio_run_many(
            [task.create_bulk_run_item()], wait_for_result=False
        )
    )

    x9 = await task.run(wait_for_result=False).aio_result()
    x10 = await (await task.aio_run(wait_for_result=False)).aio_result()
    x11 = await anext(
        await x.aio_result()
        for x in task.run_many([task.create_bulk_run_item()], wait_for_result=False)
    )
    x12 = await anext(
        await x.aio_result()
        for x in await task.aio_run_many(
            [task.create_bulk_run_item()], wait_for_result=False
        )
    )

    x13, run_id_13 = task.run(return_workflow_run_id=True)
    x14, run_id_14 = await task.aio_run(return_workflow_run_id=True)

    assert run_id_13 != run_id_14
    assert all(
        x == {"result": "Hello, world!"}
        for x in [x1, x2, x3, x4, x5, x6, x7, x8, x9, x10, x11, x12, x13, x14]
    )
