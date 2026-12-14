# frozen_string_literal: true

require "securerandom"
require_relative "../spec_helper"
require_relative "worker"

RSpec.describe "DynamicDag" do
  it "creates, fetches, rebuilds, and runs a dynamic DAG" do
    dag = HATCHET.dynamic_dag(
      name: "dynamic-dag-#{SecureRandom.uuid}",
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
    created = dag.create

    expect(dag.create.workflow_id).to eq(created.workflow_id)

    tasks = [DYNAMIC_DAG_GREET, DYNAMIC_DAG_SHOUT, DYNAMIC_DAG_SKIPPED]

    fetched = HATCHET.dynamic_dags.get(created.workflow_id, tasks: tasks)
    expect(fetched.workflow_id).to eq(created.workflow_id)
    expect(fetched.name).to eq(created.name)

    rebuilt = HATCHET.dynamic_dags.from_json(created.to_json, tasks: tasks)
    expect(rebuilt.to_json).to eq(created.to_json)

    result = rebuilt.run({ "name" => "Hatchet" })

    expect(rebuilt.get_task_output(result, DYNAMIC_DAG_GREET)["message"]).to eq("Hello, Hatchet!")
    expect(rebuilt.get_task_output(result, DYNAMIC_DAG_SHOUT)["message"]).to eq("HELLO, HATCHET!")
    expect(result["dynamic_dag_skipped"]).to eq({ "skipped" => true })
  end
end
