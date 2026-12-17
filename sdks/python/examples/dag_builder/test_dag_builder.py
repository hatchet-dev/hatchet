import asyncio
from typing import Any
from uuid import uuid4

import pytest

from examples.dag_builder.builder import (
    STEP_LIBRARY,
    DagDefinition,
    acme_definition,
    build_dag,
    globex_definition,
)
from examples.dag_builder.worker import LeadInput
from hatchet_sdk import Hatchet


async def create_and_run(
    hatchet: Hatchet, definition: DagDefinition, lead: LeadInput
) -> dict[str, Any]:
    created = await build_dag(
        definition.model_copy(update={"customer_id": str(uuid4())})
    ).aio_create()
    dag = hatchet.dynamic_dags.from_json(
        created.to_json(), tasks=list(STEP_LIBRARY.values())
    )

    return await dag.aio_run(lead)


@pytest.mark.asyncio(loop_scope="session")
async def test_customers_route_the_same_lead_differently(hatchet: Hatchet) -> None:
    lead = LeadInput(email="ada@bigco.com")

    acme_result, globex_result = await asyncio.gather(
        create_and_run(hatchet, acme_definition, lead),
        create_and_run(hatchet, globex_definition, lead),
    )

    assert acme_result == {
        "look_up_company": {"employees": 5000},
        "notify_sales": {"message": "New lead: ada@bigco.com"},
        "send_welcome_email": {"skipped": True},
        "update_crm": {"email": "ada@bigco.com"},
    }
    assert globex_result == {
        "send_welcome_email": {"message": "Welcome, ada@bigco.com!"},
        "send_follow_up_email": {"message": "Any questions, ada@bigco.com?"},
        "check_crm": {"previous_deals": 0},
        "notify_sales": {"skipped": True},
    }
