# frozen_string_literal: true

require "securerandom"
require_relative "../spec_helper"
require_relative "builder"

RSpec.describe "DagBuilder" do
  def skipped_steps(result)
    result.select { |_name, output| output == { "skipped" => true } }.keys
  end

  it "builds a DAG from a definition and takes a different branch for each lead" do
    created = build_dag({ **LEAD_ROUTING_DEFINITION, id: SecureRandom.uuid }).create
    dag = HATCHET.dynamic_dags.from_json(created.to_json, tasks: STEP_LIBRARY.values)

    big_lead = dag.run({ "email" => "ada@bigco.com" })
    small_lead = dag.run({ "email" => "bob@smallco.com" })

    expect(skipped_steps(big_lead)).to eq([SEND_NURTURE_EMAIL.name.to_s])
    expect(dag.get_task_output(big_lead, UPDATE_CRM)["last_message"]).to eq("Do you have time for a call, ada@bigco.com?")

    expect(skipped_steps(small_lead)).to contain_exactly(NOTIFY_SALES.name.to_s, SEND_FOLLOW_UP.name.to_s)
    expect(dag.get_task_output(small_lead, UPDATE_CRM)["last_message"]).to eq("Welcome, bob@smallco.com!")
  end
end
