from datetime import timedelta

from pydantic import BaseModel

from hatchet_sdk import Context, DurableContext, Hatchet
from hatchet_sdk.runnables.eviction import EvictionPolicy

hatchet = Hatchet()


class DetachedChildResult(BaseModel):
    child_run_id: str
    child_retry_count: int
    invocation_count: int


@hatchet.task()
async def detached_child(input: None, ctx: Context) -> dict[str, int]:
    return {"retry_count": ctx.retry_count}


@hatchet.durable_task(
    execution_timeout=timedelta(seconds=45),
    eviction_policy=EvictionPolicy(ttl=timedelta(seconds=1)),
)
async def reads_detached_child_result(
    input: None, ctx: DurableContext
) -> DetachedChildResult:
    ref = await detached_child.aio_run(
        wait_for_result=False, additional_metadata=ctx.additional_metadata
    )
    child_result = await ref.aio_result()

    await ctx.aio_sleep_for(timedelta(seconds=8))

    return DetachedChildResult(
        child_run_id=ref.workflow_run_id,
        child_retry_count=child_result["retry_count"],
        invocation_count=ctx.invocation_count,
    )
