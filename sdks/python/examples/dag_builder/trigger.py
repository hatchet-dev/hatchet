from examples.dag_builder.builder import (
    STEP_LIBRARY,
    build_dag,
    lead_routing_definition,
)
from examples.dag_builder.worker import LeadInput, hatchet, update_crm

# > Create the DAG when a customer saves
saved_dag = build_dag(lead_routing_definition).create().to_json()
# !!

# > Run the saved DAG
dag = hatchet.dynamic_dags.from_json(saved_dag, tasks=list(STEP_LIBRARY.values()))

result = dag.run(LeadInput(email="ada@bigco.com"))
# !!

print(dag.get_task_output(result, update_crm).last_message)
