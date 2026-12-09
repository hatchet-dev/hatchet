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
from hatchet_sdk import Hatchet
from hatchet_sdk.exceptions import PayloadDecryptionError

PLAINTEXT = "anna karenina"


async def payloads_by_client_read_site(
    client: Hatchet,
    workflow_run_id: str,
    test_run_id: str,
    cron_id: str,
    scheduled_run_id: str,
    event_id: str,
) -> dict[str, str]:
    run = await client.runs.aio_get(workflow_run_id)
    task_run = await client.runs.aio_get_task_run(run.tasks[0].task_external_id)
    listed_runs = await client.runs.aio_list(
        additional_metadata={"test_run_id": test_run_id}
    )
    details = await client.runs.aio_get_details(workflow_run_id)
    cron = await client.crons.aio_get(cron_id)
    scheduled_run = await client.scheduled.aio_get(scheduled_run_id)
    event = await client.events.aio_get(event_id)
    listed_events = await client.events.aio_list(event_ids=[event_id])

    payloads_by_read_site: dict[str, Any] = {
        "runs.get run": [run.run.input, run.run.output],
        "runs.get tasks": [[task.input, task.output] for task in run.tasks],
        "runs.get_task_run": [task_run.input, task_run.output],
        "runs.list": [[listed.input, listed.output] for listed in listed_runs],
        "runs.list children": [
            [child.input, child.output]
            for listed in listed_runs
            for child in listed.children or []
        ],
        "runs.get_details input": details.input,
        "runs.get_details task outputs": [
            task_run_detail.output for task_run_detail in details.task_runs.values()
        ],
        "crons.get": cron.input,
        "scheduled.get": scheduled_run.input,
        "events.get": event.payload,
        "events.list": [listed.payload for listed in listed_events],
    }

    return {
        read_site: json.dumps(payloads, default=str).lower()
        for read_site, payloads in payloads_by_read_site.items()
    }


@pytest.mark.parametrize(
    "on_demand_worker",
    [
        ["poetry", "run", "python", "examples/encryption/worker.py"],
    ],
    indirect=True,
)
@pytest.mark.asyncio(loop_scope="session")
async def test_every_read_site_decrypts_and_engine_only_stores_ciphertext(
    on_demand_worker: Popen[Any],
) -> None:
    test_run_id = str(uuid4())
    workflow_input = EncryptedInput(name="Anna Karenina", role="protagonist")
    expected_output = {"summary": "ANNA KARENINA: PROTAGONIST"}
    client_without_key = Hatchet()

    ## The worker decrypts the workflow input and the parent task's output to produce this.
    ref = await encrypted_workflow.aio_run(
        workflow_input,
        wait_for_result=False,
        additional_metadata={"test_run_id": test_run_id},
    )

    assert (await ref.aio_result())[shout.name] == expected_output
    assert (await asyncio.to_thread(ref.result))[shout.name] == expected_output
    assert (await hatchet.runs.aio_get_result(ref.workflow_run_id))[
        shout.name
    ] == expected_output

    with pytest.raises(PayloadDecryptionError):
        await client_without_key.runs.aio_get_result(ref.workflow_run_id)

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

    assert event.payload == workflow_input.model_dump()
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
        with_key = await payloads_by_client_read_site(
            hatchet,
            ref.workflow_run_id,
            test_run_id,
            cron.id,
            scheduled_run.id,
            event.id,
        )
        without_key = await payloads_by_client_read_site(
            client_without_key,
            ref.workflow_run_id,
            test_run_id,
            cron.id,
            scheduled_run.id,
            event.id,
        )
    finally:
        await hatchet.crons.aio_delete(cron.id)
        await hatchet.scheduled.aio_delete(scheduled_run.id)

    assert {
        read_site for read_site, payloads in with_key.items() if PLAINTEXT in payloads
    } == set(with_key)

    ## A client without the key only omits payloads that are encrypted, so plain text
    ## stored by the engine would show up here.
    assert {
        read_site
        for read_site, payloads in without_key.items()
        if PLAINTEXT in payloads
    } == set()
