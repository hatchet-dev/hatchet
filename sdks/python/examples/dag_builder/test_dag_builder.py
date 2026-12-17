import asyncio
from typing import Any
from uuid import uuid4

import pytest

from examples.dag_builder.builder import (
    STEP_LIBRARY,
    build_dag,
    lead_routing_definition,
)
from examples.dag_builder.worker import (
    LeadInput,
    notify_sales,
    send_follow_up,
    send_nurture_email,
    update_crm,
)
from hatchet_sdk import Hatchet


def skipped_steps(result: dict[str, Any]) -> set[str]:
    return {name for name, output in result.items() if output == {"skipped": True}}


@pytest.mark.asyncio(loop_scope="session")
async def test_dag_builder(hatchet: Hatchet) -> None:
    definition = lead_routing_definition.model_copy(update={"id": str(uuid4())})
    created = await build_dag(definition).aio_create()
    dag = hatchet.dynamic_dags.from_json(
        created.to_json(), tasks=list(STEP_LIBRARY.values())
    )

    big_lead, small_lead = await asyncio.gather(
        dag.aio_run(LeadInput(email="ada@bigco.com")),
        dag.aio_run(LeadInput(email="bob@smallco.com")),
    )

    assert skipped_steps(big_lead) == {send_nurture_email._task.name}
    assert dag.get_task_output(big_lead, update_crm).last_message == (
        "Do you have time for a call, ada@bigco.com?"
    )

    assert skipped_steps(small_lead) == {
        notify_sales._task.name,
        send_follow_up._task.name,
    }
    assert dag.get_task_output(small_lead, update_crm).last_message == (
        "Welcome, bob@smallco.com!"
    )
