# frozen_string_literal: true

require_relative "../spec_helper"
require_relative "worker"

RSpec.describe "DynamicDag" do
  it "creates, saves, rebuilds, and runs a dynamic DAG" do
    dag = HATCHET.dynamic_dag(
      name: "dynamic-dag",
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

    saved = created.to_json

    rebuilt = HATCHET.dynamic_dag_from_json(
      saved,
      tasks: [DYNAMIC_DAG_GREET, DYNAMIC_DAG_SHOUT, DYNAMIC_DAG_SKIPPED],
    )
    result = rebuilt.run({ "name" => "Hatchet" })

    expect(rebuilt.to_json).to eq(saved)
    expect(rebuilt.get_task_output(result, DYNAMIC_DAG_GREET)["message"]).to eq("Hello, Hatchet!")
    expect(rebuilt.get_task_output(result, DYNAMIC_DAG_SHOUT)["message"]).to eq("HELLO, HATCHET!")
    expect(result["dynamic_dag_skipped"]).to eq({ "skipped" => true })
  end
end
