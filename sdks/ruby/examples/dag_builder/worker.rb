# frozen_string_literal: true

require "hatchet-sdk"

HATCHET = Hatchet::Client.new(debug: true) unless defined?(HATCHET)

# > Define the step library
ENRICH_LEAD = HATCHET.task(name: "enrich_lead") do |input, ctx|
  { "employees" => input["email"].end_with?("@bigco.com") ? 5000 : 10 }
end

CHECK_CRM = HATCHET.task(name: "check_crm") do |input, ctx|
  { "previous_deals" => input["email"].end_with?("@bigco.com") ? 1 : 0 }
end

SCORE_LEAD = HATCHET.task(name: "score_lead") do |input, ctx|
  employees = ctx.task_output(ENRICH_LEAD)["employees"]
  previous_deals = ctx.task_output(CHECK_CRM)["previous_deals"]

  { "score" => [(employees / 100) + (previous_deals * 25), 100].min }
end

NOTIFY_SALES = HATCHET.task(name: "notify_sales") do |input, ctx|
  { "message" => "New lead: #{input["email"]}" }
end

SEND_FOLLOW_UP = HATCHET.task(name: "send_follow_up") do |input, ctx|
  { "message" => "Do you have time for a call, #{input["email"]}?" }
end

SEND_NURTURE_EMAIL = HATCHET.task(name: "send_nurture_email") do |input, ctx|
  { "message" => "Welcome, #{input["email"]}!" }
end

UPDATE_CRM = HATCHET.task(name: "update_crm") do |input, ctx|
  last_step = ctx.was_skipped?(SEND_FOLLOW_UP) ? SEND_NURTURE_EMAIL : SEND_FOLLOW_UP

  { "last_message" => ctx.task_output(last_step)["message"] }
end
# !!

def main
  # > Register the step library
  worker = HATCHET.worker(
    "dag-builder-worker",
    workflows: [
      ENRICH_LEAD, CHECK_CRM, SCORE_LEAD, NOTIFY_SALES, SEND_FOLLOW_UP, SEND_NURTURE_EMAIL, UPDATE_CRM,
    ],
  )
  worker.start
  # !!
end

main if __FILE__ == $PROGRAM_NAME
