# frozen_string_literal: true

require_relative "worker"

# > Write an example definition
LEAD_ROUTING_DEFINITION = {
  id: "customer-123",
  steps: [
    { task: ENRICH_LEAD.name.to_s },
    { task: CHECK_CRM.name.to_s },
    { task: SCORE_LEAD.name.to_s, after: [ENRICH_LEAD.name.to_s, CHECK_CRM.name.to_s] },
    {
      task: NOTIFY_SALES.name.to_s,
      after: [SCORE_LEAD.name.to_s],
      skip_if: { step: SCORE_LEAD.name.to_s, field: "score", operator: "<", value: 50 },
    },
    { task: SEND_FOLLOW_UP.name.to_s, after: [NOTIFY_SALES.name.to_s], delay_seconds: 2 },
    {
      task: SEND_NURTURE_EMAIL.name.to_s,
      after: [SCORE_LEAD.name.to_s],
      skip_if: { step: SCORE_LEAD.name.to_s, field: "score", operator: ">=", value: 50 },
    },
    { task: UPDATE_CRM.name.to_s, after: [SEND_FOLLOW_UP.name.to_s, SEND_NURTURE_EMAIL.name.to_s] },
  ],
}.freeze
# !!

# > Build a DAG from a definition
STEP_LIBRARY = [
  ENRICH_LEAD, CHECK_CRM, SCORE_LEAD, NOTIFY_SALES, SEND_FOLLOW_UP, SEND_NURTURE_EMAIL, UPDATE_CRM,
].to_h { |step| [step.name.to_s, step] }.freeze

def to_parent_condition(skip_if)
  Hatchet::ParentCondition.new(
    parent: STEP_LIBRARY.fetch(skip_if[:step]),
    expression: "output.#{skip_if[:field]} #{skip_if[:operator]} #{skip_if[:value]}",
  )
end

def build_dag(definition)
  HATCHET.dynamic_dag(
    name: "lead-routing-#{definition[:id]}",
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
