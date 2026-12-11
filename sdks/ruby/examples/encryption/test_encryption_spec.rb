# frozen_string_literal: true

require "json"
require "securerandom"
require_relative "../spec_helper"
require_relative "../worker_fixture"
require_relative "worker"

RSpec.describe "Payload encryption" do
  around do |example|
    HatchetWorkerFixture.with_worker(
      ["bundle", "exec", "ruby", File.expand_path("worker.rb", __dir__)],
      healthcheck_port: 8007
    ) do
      example.run
    end
  end

  def serialize_response(response)
    response.respond_to?(:to_hash) ? JSON.generate(response.to_hash) : response.to_json
  end

  it "decrypts awaited results and leaves fetched payloads as ciphertext" do
    test_run_id = SecureRandom.uuid
    workflow_input = { "name" => "Anna Karenina", "role" => "protagonist" }
    expected_output = { "summary" => "ANNA KARENINA: PROTAGONIST" }

    # The worker decrypts the workflow input and the parent task's output to produce this.
    ref = ENCRYPTED_WORKFLOW.run_no_wait(
      workflow_input,
      options: Hatchet::TriggerWorkflowOptions.new(additional_metadata: { "test_run_id" => test_run_id })
    )

    expect(ref.result["shout"]).to eq(expected_output)

    # The durable task decrypts its child's result on the worker.
    expect(DURABLE_PARENT_OF_ENCRYPTED_CHILD.run["summary"]).to eq("ANNA KARENINA: CHILD")

    # The durable task decrypts the payload of the event it waited for.
    waiter_ref = WAIT_FOR_ENCRYPTED_EVENT.run_no_wait
    wait_for_running_status(HATCHET_WITH_ENCRYPTION, waiter_ref.workflow_run_id)
    sleep 3

    event = HATCHET_WITH_ENCRYPTION.events.push(ENCRYPTED_EVENT_KEY, workflow_input, encrypt_payload: true)

    expect(waiter_ref.result["summary"]).to eq("Anna Karenina: protagonist")

    cron = ENCRYPTED_WORKFLOW.create_cron("encryption-#{test_run_id}", "0 0 1 1 *", input: workflow_input)
    scheduled_run = ENCRYPTED_WORKFLOW.schedule(Time.now + (24 * 60 * 60), input: workflow_input).scheduled_workflows.first

    begin
      details = HATCHET_WITH_ENCRYPTION.runs.get_details(ref.workflow_run_id)
      responses_by_read_site = {
        "runs.get" => HATCHET_WITH_ENCRYPTION.runs.get(ref.workflow_run_id),
        "runs.get_task_run" => HATCHET_WITH_ENCRYPTION.runs.get_task_run(details.tasks.first.task_external_id),
        "runs.list" => HATCHET_WITH_ENCRYPTION.runs.list(additional_metadata: { "test_run_id" => test_run_id }),
        "runs.get_details" => details,
        "runs.get_result" => HATCHET_WITH_ENCRYPTION.runs.get_result(ref.workflow_run_id),
        "cron.get" => HATCHET_WITH_ENCRYPTION.cron.get(cron.metadata.id),
        "scheduled.get" => HATCHET_WITH_ENCRYPTION.scheduled.get(scheduled_run.id),
        "events.push" => event,
        "events.get" => HATCHET_WITH_ENCRYPTION.events.get(event.event_id),
        "events.list" => HATCHET_WITH_ENCRYPTION.events.list(event_ids: [event.event_id]),
      }
    ensure
      HATCHET_WITH_ENCRYPTION.cron.delete(cron.metadata.id)
      HATCHET_WITH_ENCRYPTION.scheduled.delete(scheduled_run.id)
    end

    read_sites_returning_plaintext = responses_by_read_site.select do |_read_site, response|
      serialize_response(response).downcase.include?("anna karenina")
    end

    expect(read_sites_returning_plaintext.keys).to eq([])
  end
end
