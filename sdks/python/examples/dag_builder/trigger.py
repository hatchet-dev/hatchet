import asyncio
from typing import Any

from examples.dag_builder.builder import (
    acme_definition,
    build_dag,
    globex_definition,
)
from examples.dag_builder.worker import LeadInput


async def main() -> None:
    # > Create a DAG when a customer saves
    built_dags = {
        definition.customer_id: build_dag(definition)
        for definition in (acme_definition, globex_definition)
    }

    ## you can save these to your db if you like using `DynamicDag.to_json()`
    saved_dags = {
        customer_id: await built_dags[customer_id].aio_create()
        for customer_id in built_dags
    }

    # !!

    # > Run a customer's DAG
    async def route_lead(customer_id: str, lead: LeadInput) -> dict[str, Any]:
        ## if saved, you can load it from the DB using `hatchet.dynamic_dags.from_json`
        dag = saved_dags[customer_id]

        return await dag.aio_run(lead)

    lead = LeadInput(email="ada@bigco.com")

    print(await route_lead("acme", lead))
    print(await route_lead("globex", lead))
    # !!


if __name__ == "__main__":
    asyncio.run(main())
