# frozen_string_literal: true

require "hatchet-sdk"

HATCHET = Hatchet::Client.new(debug: true) unless defined?(HATCHET)

# > Define the step library
LOOK_UP_COMPANY = HATCHET.task(name: "look_up_company") do |input, ctx|
  { "employees" => input["email"].end_with?("@bigco.com") ? 5000 : 10 }
end

CHECK_CRM = HATCHET.task(name: "check_crm") do |input, ctx|
  { "previous_deals" => input["email"].end_with?("@smallco.com") ? 2 : 0 }
end

NOTIFY_SALES = HATCHET.task(name: "notify_sales") do |input, ctx|
  { "message" => "New lead: #{input["email"]}" }
end

SEND_WELCOME_EMAIL = HATCHET.task(name: "send_welcome_email") do |input, ctx|
  { "message" => "Welcome, #{input["email"]}!" }
end

SEND_FOLLOW_UP_EMAIL = HATCHET.task(name: "send_follow_up_email") do |input, ctx|
  { "message" => "Any questions, #{input["email"]}?" }
end

UPDATE_CRM = HATCHET.task(name: "update_crm") do |input, ctx|
  { "email" => input["email"] }
end
# !!

def main
  # > Register the step library
  worker = HATCHET.worker(
    "dag-builder-worker",
    workflows: [
      LOOK_UP_COMPANY, CHECK_CRM, NOTIFY_SALES, SEND_WELCOME_EMAIL, SEND_FOLLOW_UP_EMAIL, UPDATE_CRM,
    ],
  )
  worker.start
  # !!
end

main if __FILE__ == $PROGRAM_NAME
