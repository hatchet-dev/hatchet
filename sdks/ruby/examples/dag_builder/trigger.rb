# frozen_string_literal: true

require_relative "builder"

# > Create a DAG when a customer saves
SAVED_DAGS = [ACME_DEFINITION, GLOBEX_DEFINITION].to_h do |definition|
  [definition[:customer_id], build_dag(definition).create.to_json]
end
# !!

# > Run a customer's DAG
def route_lead(customer_id, lead)
  dag = HATCHET.dynamic_dags.from_json(SAVED_DAGS.fetch(customer_id), tasks: STEP_LIBRARY.values)

  dag.run(lead)
end

lead = { "email" => "ada@bigco.com" }

puts route_lead("acme", lead)
puts route_lead("globex", lead)
# !!
