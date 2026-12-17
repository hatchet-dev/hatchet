# frozen_string_literal: true

require_relative "builder"

# > Create the DAG when a customer saves
saved_dag = build_dag(LEAD_ROUTING_DEFINITION).create.to_json
# !!

# > Run the saved DAG
dag = HATCHET.dynamic_dags.from_json(saved_dag, tasks: STEP_LIBRARY.values)

result = dag.run({ "email" => "ada@bigco.com" })
# !!

puts dag.get_task_output(result, UPDATE_CRM)["last_message"]
