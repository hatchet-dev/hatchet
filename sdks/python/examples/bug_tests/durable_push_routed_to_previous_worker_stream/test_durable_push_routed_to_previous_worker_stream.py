import asyncio
from pathlib import Path
from uuid import uuid4

import pytest

from examples.bug_tests.durable_push_routed_to_previous_worker_stream.worker import (
    AlternatingWorkersInput,
    UnsentEventInput,
    durable_task_on_alternating_workers,
    durable_task_waiting_for_unsent_event,
)
from examples.test_utils import poll_until, wait_for_run_status
from hatchet_sdk import Hatchet
from hatchet_sdk.clients.rest.models.worker_status import WorkerStatus
from tests.worker_fixture import get_free_port, hatchet_worker

COMMAND = [
    "poetry",
    "run",
    "python",
    "examples/bug_tests/durable_push_routed_to_previous_worker_stream/worker.py",
]

# The scheduler reloads its worker list every 5s (leaseRefreshInterval), so a pause only
# keeps a worker from being assigned work once a reload has seen it.
SCHEDULER_WORKER_RELOAD_WAIT_SECONDS = 6


async def active_worker_id(hatchet: Hatchet, worker_name: str) -> str:
    namespaced_worker_name = hatchet.config.apply_namespace(worker_name)

    workers = await poll_until(
        hatchet.workers.aio_list,
        lambda workers: any(
            w.name == namespaced_worker_name and w.status == WorkerStatus.ACTIVE
            for w in workers
        ),
        description=f"worker {worker_name} to be active",
        timeout=30.0,
        interval=1.0,
    )

    return next(
        w.metadata.id
        for w in workers
        if w.name == namespaced_worker_name and w.status == WorkerStatus.ACTIVE
    )


async def wait_for_log_line(log_path: Path, line: str) -> None:
    async def read_lines() -> list[str]:
        return (await asyncio.to_thread(log_path.read_text)).splitlines()

    await poll_until(
        read_lines,
        lambda lines: line in lines,
        description=f"log line {line!r}",
        timeout=30.0,
        interval=0.2,
    )


@pytest.mark.timeout(240, func_only=True)
@pytest.mark.asyncio(loop_scope="session")
async def test_result_reaches_worker_returning_to_a_durable_task_it_ran_before(
    hatchet: Hatchet, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """
    A dispatcher routes pushed results for a durable task to the stream that most recently
    saw the task for the first time. Invocation 1 runs on worker A, invocation 2 on worker B
    (B's stream takes the routing), and invocation 3 back on A. A's stream had already seen
    the task, so it never took the routing back, and the child result A waits for in
    invocation 3 is pushed to B's stream, where it is held waiting for satisfied_order 1
    until the hold times out and evicts the task.
    """
    suffix = uuid4().hex[:8]
    worker_a_name = f"push-routing-worker-a-{suffix}"
    worker_b_name = f"push-routing-worker-b-{suffix}"
    log_path = tmp_path / "invocations.log"
    log_path.write_text("")

    task_input = AlternatingWorkersInput(
        first_event_key=f"push-routing-first-{suffix}",
        second_event_key=f"push-routing-second-{suffix}",
        log_path=str(log_path),
    )

    monkeypatch.setenv("HATCHET_TEST_WORKER_NAME", worker_a_name)
    monkeypatch.setenv("HATCHET_TEST_SKIP_LONG_PENDING_WORKER_STATUS", "1")

    with hatchet_worker(COMMAND, get_free_port()):
        worker_a_id = await active_worker_id(hatchet, worker_a_name)

        ref = await durable_task_on_alternating_workers.aio_run(
            task_input, wait_for_result=False
        )
        await wait_for_log_line(log_path, f"{worker_a_name} started 1")

        monkeypatch.setenv("HATCHET_TEST_WORKER_NAME", worker_b_name)
        monkeypatch.setenv("HATCHET_TEST_EVICTION_TTL_SECONDS", "1")
        monkeypatch.delenv("HATCHET_TEST_SKIP_LONG_PENDING_WORKER_STATUS")

        with hatchet_worker(COMMAND, get_free_port()):
            worker_b_id = await active_worker_id(hatchet, worker_b_name)

            await hatchet.workers.aio_pause(worker_a_id)
            await asyncio.sleep(SCHEDULER_WORKER_RELOAD_WAIT_SECONDS)

            unsent_event_ref = await durable_task_waiting_for_unsent_event.aio_run(
                UnsentEventInput(
                    event_key=f"push-routing-unsent-{suffix}", log_path=str(log_path)
                ),
                wait_for_result=False,
            )
            await wait_for_log_line(
                log_path, f"{worker_b_name} waiting for unsent event"
            )

            await hatchet.events.aio_push(task_input.first_event_key, {})
            await wait_for_log_line(log_path, f"{worker_b_name} evicted 2")

            await hatchet.workers.aio_unpause(worker_a_id)
            await hatchet.workers.aio_pause(worker_b_id)
            await asyncio.sleep(SCHEDULER_WORKER_RELOAD_WAIT_SECONDS)
            await hatchet.events.aio_push(task_input.second_event_key, {})
            await wait_for_log_line(log_path, f"{worker_a_name} started 3")

            try:
                await wait_for_run_status(
                    hatchet, ref.workflow_run_id, "COMPLETED", timeout=120
                )
            finally:
                await hatchet.runs.aio_cancel(unsent_event_ref.workflow_run_id)

    details = await hatchet.runs.aio_get_details(ref.workflow_run_id)
    output = next(iter(details.task_runs.values())).output

    assert output == {"finished_on": worker_a_name, "invocation_count": 3}
