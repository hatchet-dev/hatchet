from examples.dag_builder.builder import (
    STEP_LIBRARY,
    acme_definition,
    build_dag,
    globex_definition,
)
from examples.dag_builder.worker import LeadInput, hatchet

# > Create a DAG when a customer saves
saved_dags = {
    definition.customer_id: build_dag(definition).create().to_json()
    for definition in (acme_definition, globex_definition)
}
# !!


# > Run a customer's DAG
def route_lead(customer_id: str, lead: LeadInput) -> dict[str, object]:
    dag = hatchet.dynamic_dags.from_json(
        saved_dags[customer_id], tasks=list(STEP_LIBRARY.values())
    )

    return dag.run(lead)


lead = LeadInput(email="ada@bigco.com")

print(route_lead("acme", lead))
print(route_lead("globex", lead))
# !!
