# frozen_string_literal: true

require "hatchet-sdk"

HATCHET = Hatchet::Client.new(debug: true) unless defined?(HATCHET)

# > Define standalone tasks
DYNAMIC_DAG_GREET = HATCHET.task(name: "dynamic_dag_greet") do |input, ctx|
  { "message" => "Hello, #{input["name"]}!" }
end

DYNAMIC_DAG_SHOUT = HATCHET.task(name: "dynamic_dag_shout") do |input, ctx|
  next { "message" => input["name"].upcase } if ctx.was_skipped?(DYNAMIC_DAG_GREET)

  { "message" => ctx.task_output(DYNAMIC_DAG_GREET)["message"].upcase }
end
# !!

DYNAMIC_DAG_SKIPPED = HATCHET.task(name: "dynamic_dag_skipped") do |input, ctx|
  { "message" => "should be skipped" }
end

def main
  worker = HATCHET.worker(
    "dynamic-dag-worker",
    workflows: [DYNAMIC_DAG_GREET, DYNAMIC_DAG_SHOUT, DYNAMIC_DAG_SKIPPED],
  )
  worker.start
end

main if __FILE__ == $PROGRAM_NAME
