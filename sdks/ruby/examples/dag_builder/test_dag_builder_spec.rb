# frozen_string_literal: true

require "securerandom"
require_relative "../spec_helper"
require_relative "builder"

RSpec.describe "DagBuilder" do
  def create_and_run(definition, lead)
    created = build_dag({ **definition, customer_id: SecureRandom.uuid }).create

    HATCHET.dynamic_dags.from_json(created.to_json, tasks: STEP_LIBRARY.values).run(lead)
  end

  it "routes the same lead differently for each customer" do
    lead = { "email" => "ada@bigco.com" }

    expect(create_and_run(ACME_DEFINITION, lead)).to eq(
      "look_up_company" => { "employees" => 5000 },
      "notify_sales" => { "message" => "New lead: ada@bigco.com" },
      "send_welcome_email" => { "skipped" => true },
      "update_crm" => { "email" => "ada@bigco.com" },
    )
    expect(create_and_run(GLOBEX_DEFINITION, lead)).to eq(
      "send_welcome_email" => { "message" => "Welcome, ada@bigco.com!" },
      "send_follow_up_email" => { "message" => "Any questions, ada@bigco.com?" },
      "check_crm" => { "previous_deals" => 0 },
      "notify_sales" => { "skipped" => true },
    )
  end
end
