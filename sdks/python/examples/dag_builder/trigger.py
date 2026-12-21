import asyncio
from typing import Any

from examples.dag_builder.builder import (
    STEP_LIBRARY,
    acme_definition,
    build_dag,
    globex_definition,
)
from examples.dag_builder.worker import LeadInput, hatchet


async def main() -> None:
    # > Create a DAG when a customer saves
    saved_dags: dict[str, str] = {}

    for definition in (acme_definition, globex_definition):
        created = await build_dag(definition).aio_create()
        saved_dags[definition.customer_id] = created.to_json()
    # !!

    # > Run a customer's DAG
    async def route_lead(customer_id: str, lead: LeadInput) -> dict[str, Any]:
        dag = hatchet.dynamic_dags.from_json(
            saved_dags[customer_id], tasks=list(STEP_LIBRARY.values())
        )

        return await dag.aio_run(lead)

    lead = LeadInput(email="ada@bigco.com")

    print(await route_lead("acme", lead))
    print(await route_lead("globex", lead))
    # !!


if __name__ == "__main__":
    asyncio.run(main())
