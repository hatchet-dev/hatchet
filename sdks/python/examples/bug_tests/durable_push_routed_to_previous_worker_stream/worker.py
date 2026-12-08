import asyncio
import os
from datetime import timedelta
from unittest.mock import patch

from pydantic import BaseModel

from hatchet_sdk import Context, DurableContext, EvictionPolicy, Hatchet
from hatchet_sdk.clients.listeners.durable_event_listener import DurableEventListener

hatchet = Hatchet()


class AlternatingWorkersInput(BaseModel):
    first_event_key: str
    second_event_key: str
    log_path: str


class UnsentEventInput(BaseModel):
    event_key: str
    log_path: str


def append_log_line(log_path: str, line: str) -> None:
    with open(log_path, "a") as f:
        f.write(line + "\n")


def eviction_policy_from_env() -> EvictionPolicy | None:
    ttl_seconds = os.environ.get("HATCHET_TEST_EVICTION_TTL_SECONDS")

    if ttl_seconds is None:
        return None

    return EvictionPolicy(
        ttl=timedelta(seconds=float(ttl_seconds)), allow_capacity_eviction=True
    )


@hatchet.task()
async def push_routing_child(_: None, ctx: Context) -> dict[str, str]:
    # finishing after the parent has started waiting means the result reaches the parent
    # through the engine's push, not through the trigger response
    await asyncio.sleep(1)
    return {"child": "done"}


@hatchet.durable_task(
    input_validator=AlternatingWorkersInput,
    retries=1,
    execution_timeout=timedelta(minutes=5),
    eviction_policy=eviction_policy_from_env(),
)
async def durable_task_on_alternating_workers(
    input: AlternatingWorkersInput, ctx: DurableContext
) -> dict[str, str | int]:
    worker_name = os.environ["HATCHET_TEST_WORKER_NAME"]
    invocation = ctx.invocation_count

    try:
        append_log_line(input.log_path, f"{worker_name} started {invocation}")

        await ctx.aio_wait_for_event(input.first_event_key, "true")

        if ctx.retry_count == 0:
            raise RuntimeError(
                "first attempt fails so the retry runs on the other worker"
            )

        await ctx.aio_wait_for_event(input.second_event_key, "true")
        await push_routing_child.aio_run()
    except asyncio.CancelledError:
        append_log_line(input.log_path, f"{worker_name} evicted {invocation}")
        raise

    return {"finished_on": worker_name, "invocation_count": invocation}


@hatchet.durable_task(
    input_validator=UnsentEventInput,
    execution_timeout=timedelta(minutes=5),
    eviction_policy=None,
)
async def durable_task_waiting_for_unsent_event(
    input: UnsentEventInput, ctx: DurableContext
) -> None:
    # keeps a long-pending wait on this worker, so it sends worker statuses the way a busy
    # production worker does
    worker_name = os.environ["HATCHET_TEST_WORKER_NAME"]
    append_log_line(input.log_path, f"{worker_name} waiting for unsent event")
    await ctx.aio_wait_for_event(input.event_key, "true")


def skip_enqueue_worker_status_for_long_pending_waiters(
    _self: DurableEventListener,
) -> None:
    return None


def main() -> None:
    if os.environ.get("HATCHET_TEST_SKIP_LONG_PENDING_WORKER_STATUS") == "1":
        # Without this, the worker re-requests a long-pending result on its own stream every
        # few seconds, which hides a result the engine pushed to a different stream.
        patch.object(
            DurableEventListener,
            "_enqueue_worker_status_for_long_pending_waiters",
            skip_enqueue_worker_status_for_long_pending_waiters,
        ).start()

    worker = hatchet.worker(
        os.environ["HATCHET_TEST_WORKER_NAME"],
        workflows=[
            push_routing_child,
            durable_task_on_alternating_workers,
            durable_task_waiting_for_unsent_event,
        ],
    )
    worker.start()


if __name__ == "__main__":
    main()
