# frozen_string_literal: true

require_relative "worker"

# > Build a dynamic DAG
dag = HATCHET.dynamic_dag(
  name: "greeting-dag",
  tasks: [
    Hatchet::DynamicDagTask.new(DYNAMIC_DAG_GREET),
    Hatchet::DynamicDagTask.new(DYNAMIC_DAG_SHOUT, parents: [DYNAMIC_DAG_GREET]),
    Hatchet::DynamicDagTask.new(
      DYNAMIC_DAG_SKIPPED,
      parents: [DYNAMIC_DAG_GREET],
      skip_if: [Hatchet::ParentCondition.new(parent: DYNAMIC_DAG_GREET, expression: "output.message != ''")],
    ),
  ],
)
# !!

# > Create the DAG
created = dag.create
# !!

# > Save and rebuild the DAG
saved = created.to_json

rebuilt = HATCHET.dynamic_dags.from_json(saved, tasks: [DYNAMIC_DAG_GREET, DYNAMIC_DAG_SHOUT, DYNAMIC_DAG_SKIPPED])
# !!

# > Run the DAG
result = rebuilt.run({ "name" => "Hatchet" })

greeting = rebuilt.get_task_output(result, DYNAMIC_DAG_GREET)
# !!

puts greeting["message"]
