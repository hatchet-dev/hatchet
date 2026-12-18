# frozen_string_literal: true

require_relative "worker"

# > Define the first customer's workflow
ACME_DEFINITION = {
  customer_id: "acme",
  steps: [
    { task: LOOK_UP_COMPANY.name.to_s },
    {
      task: NOTIFY_SALES.name.to_s,
      after: [LOOK_UP_COMPANY.name.to_s],
      skip_if: { step: LOOK_UP_COMPANY.name.to_s, field: "employees", operator: "<", value: 1000 },
    },
    {
      task: SEND_WELCOME_EMAIL.name.to_s,
      after: [LOOK_UP_COMPANY.name.to_s],
      skip_if: { step: LOOK_UP_COMPANY.name.to_s, field: "employees", operator: ">=", value: 1000 },
    },
    { task: UPDATE_CRM.name.to_s, after: [NOTIFY_SALES.name.to_s, SEND_WELCOME_EMAIL.name.to_s] },
  ],
}.freeze
# !!

# > Define the second customer's workflow
GLOBEX_DEFINITION = {
  customer_id: "globex",
  steps: [
    { task: SEND_WELCOME_EMAIL.name.to_s },
    { task: SEND_FOLLOW_UP_EMAIL.name.to_s, after: [SEND_WELCOME_EMAIL.name.to_s], delay_seconds: 2 },
    { task: CHECK_CRM.name.to_s },
    {
      task: NOTIFY_SALES.name.to_s,
      after: [CHECK_CRM.name.to_s],
      skip_if: { step: CHECK_CRM.name.to_s, field: "previous_deals", operator: "<", value: 1 },
    },
  ],
}.freeze
# !!

# > Build a DAG from a definition
STEP_LIBRARY = [
  LOOK_UP_COMPANY, CHECK_CRM, NOTIFY_SALES, SEND_WELCOME_EMAIL, SEND_FOLLOW_UP_EMAIL, UPDATE_CRM,
].to_h { |step| [step.name.to_s, step] }.freeze

def to_parent_condition(skip_if)
  Hatchet::ParentCondition.new(
    parent: STEP_LIBRARY.fetch(skip_if[:step]),
    expression: "output.#{skip_if[:field]} #{skip_if[:operator]} #{skip_if[:value]}",
  )
end

def build_dag(definition)
  HATCHET.dynamic_dag(
    name: "lead-routing-#{definition[:customer_id]}",
    tasks: definition[:steps].map do |step|
      Hatchet::DynamicDagTask.new(
        STEP_LIBRARY.fetch(step[:task]),
        parents: step.fetch(:after, []).map { |parent| STEP_LIBRARY.fetch(parent) },
        wait_for: step[:delay_seconds] ? [Hatchet::SleepCondition.new(step[:delay_seconds])] : [],
        skip_if: step[:skip_if] ? [to_parent_condition(step[:skip_if])] : [],
      )
    end,
  )
end
# !!
