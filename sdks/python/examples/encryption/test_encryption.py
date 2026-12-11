import asyncio
import json
from datetime import UTC, datetime, timedelta
from subprocess import Popen
from typing import Any
from uuid import uuid4

import pytest

from examples.encryption.worker import (
    ENCRYPTED_EVENT_KEY,
    EncryptedEventWaiterInput,
    EncryptedInput,
    durable_parent_of_encrypted_child,
    encrypted_workflow,
    hatchet,
    shout,
    wait_for_encrypted_event,
)

PLAINTEXT = "anna karenina"


@pytest.mark.parametrize(
    "on_demand_worker",
    [
        ["poetry", "run", "python", "examples/encryption/worker.py"],
    ],
    indirect=True,
)
@pytest.mark.asyncio(loop_scope="session")
async def test_awaited_results_decrypt_and_fetched_payloads_stay_ciphertext(
    on_demand_worker: Popen[Any],
) -> None:
    test_run_id = str(uuid4())
    workflow_input = EncryptedInput(name="Anna Karenina", role="protagonist")
    expected_output = {"summary": "ANNA KARENINA: PROTAGONIST"}

    ## The worker decrypts the workflow input and the parent task's output to produce this.
    ref = await encrypted_workflow.aio_run(
        workflow_input,
        wait_for_result=False,
        additional_metadata={"test_run_id": test_run_id},
    )

    assert (await ref.aio_result())[shout.name] == expected_output
    assert (await asyncio.to_thread(ref.result))[shout.name] == expected_output

    ## The durable task decrypts its child's result on the worker.
    durable_parent_output = await durable_parent_of_encrypted_child.aio_run()

    assert durable_parent_output.summary == "ANNA KARENINA: CHILD"

    ## The durable task decrypts the payload of the event it waited for.
    event = await hatchet.events.aio_push(
        ENCRYPTED_EVENT_KEY,
        workflow_input.model_dump(),
        scope=test_run_id,
        encrypt_payload=True,
    )

    assert (
        await wait_for_encrypted_event.aio_run(
            EncryptedEventWaiterInput(scope=test_run_id)
        )
    ).summary == "Anna Karenina: protagonist"

    cron = await encrypted_workflow.aio_create_cron(
        f"encryption-{test_run_id}", "0 0 1 1 *", workflow_input
    )
    scheduled_run = await encrypted_workflow.aio_schedule(
        datetime.now(UTC) + timedelta(days=1), workflow_input
    )

    try:
        run = await hatchet.runs.aio_get(ref.workflow_run_id)
        task_run = await hatchet.runs.aio_get_task_run(run.tasks[0].task_external_id)
        listed_runs = await hatchet.runs.aio_list(
            additional_metadata={"test_run_id": test_run_id}
        )
        payloads_by_read_site: dict[str, Any] = {
            "runs.get": [run.run.input, run.run.output]
            + [[task.input, task.output] for task in run.tasks],
            "runs.get_task_run": [task_run.input, task_run.output],
            "runs.list": [[listed.input, listed.output] for listed in listed_runs],
            "runs.get_details": await hatchet.runs.aio_get_details(ref.workflow_run_id),
            "runs.get_result": await hatchet.runs.aio_get_result(ref.workflow_run_id),
            "crons.get": (await hatchet.crons.aio_get(cron.id)).input,
            "scheduled.get": (await hatchet.scheduled.aio_get(scheduled_run.id)).input,
            "events.push": event.payload,
            "events.get": (await hatchet.events.aio_get(event.id)).payload,
            "events.list": [
                listed.payload
                for listed in await hatchet.events.aio_list(event_ids=[event.id])
            ],
        }
    finally:
        await hatchet.crons.aio_delete(cron.id)
        await hatchet.scheduled.aio_delete(scheduled_run.id)

    assert {
        read_site
        for read_site, payloads in payloads_by_read_site.items()
        if PLAINTEXT in json.dumps(payloads, default=str).lower()
    } == set()
