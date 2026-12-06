# frozen_string_literal: true

require "spec_helper"

RSpec.describe Hatchet::Clients::Grpc::EventClient do
  let(:logger) { instance_double(Logger, debug: nil, warn: nil) }
  let(:config) { instance_double(Hatchet::Config, logger: logger, auth_metadata: {}) }
  let(:grpc_stub) { instance_double(EventsService::Stub) }
  let(:batches) { [] }
  let(:entered) { Queue.new }
  let(:release) { Queue.new }
  let(:accepted) { BulkPutLogResponse.new(rejected_count: 0) }

  subject(:client) { described_class.new(config: config, channel: nil) }

  before do
    client.instance_variable_set(:@stub, grpc_stub)
  end

  # the first BulkPutLog waits for +release+, so the lines logged meanwhile queue up behind it
  def hold_first_batch
    allow(grpc_stub).to receive(:bulk_put_log) do |request, **|
      batches << request.logs.map(&:message)
      if batches.length == 1
        entered << true
        release.pop
      end
      accepted
    end
  end

  def log_while_first_batch_is_held(*messages)
    hold_first_batch
    client.put_log(step_run_id: "run", message: messages.first)
    entered.pop
    messages.drop(1).each { |m| client.put_log(step_run_id: "run", message: m) }
    release << true
    client.flush_logs
  end

  describe "#put_log" do
    it "returns before the line is sent and batches the lines logged meanwhile" do
      messages = Array.new(251) { |i| "line #{i}" }

      log_while_first_batch_is_held(*messages)

      expect(batches.map(&:length)).to eq([1, 100, 100, 50])
      expect(batches.flatten).to eq(messages)
    end

    it "stamps each line with the time it was logged" do
      allow(grpc_stub).to receive(:bulk_put_log) do |request, **|
        batches.concat(request.logs.to_a)
        accepted
      end

      before = Time.now.to_i
      client.put_log(step_run_id: "run", message: "hello")
      client.flush_logs

      expect(batches.first.task_run_external_id).to eq("run")
      expect(batches.first.created_at.seconds).to be >= before
    end

    it "keeps a batch under the byte budget, sending a larger line on its own" do
      large = "x" * 4_000
      stub_const("#{described_class}::MAX_LOG_BATCH_BYTES", 9_000)

      log_while_first_batch_is_held("first", "a#{large}", "b#{large}", "c#{large * 3}", "d#{large}")

      expect(batches.map { |b| b.map { |m| m[0] } }).to eq([["f"], %w[a b], ["c"], ["d"]])
    end

    it "drops lines once the queue is full" do
      log_while_first_batch_is_held(*Array.new(1 + described_class::MAX_QUEUED_LOGS + 5) { |i| "line #{i}" })

      expect(batches.sum(&:length)).to eq(1 + described_class::MAX_QUEUED_LOGS)
      expect(logger).to have_received(:warn).with("log queue is full, dropping log message").exactly(5).times
    end

    it "sends one line at a time to an engine without BulkPutLog" do
      sent = []
      allow(grpc_stub).to receive(:bulk_put_log).and_raise(GRPC::Unimplemented)
      allow(grpc_stub).to receive(:put_log) { |request, **| sent << request.message }

      client.put_log(step_run_id: "run", message: "a")
      client.flush_logs
      client.put_log(step_run_id: "run", message: "b")
      client.flush_logs

      expect(grpc_stub).to have_received(:bulk_put_log).once
      expect(sent).to eq(%w[a b])
    end

    it "does not fall back to PutLog when BulkPutLog fails otherwise" do
      allow(grpc_stub).to receive(:bulk_put_log).and_raise(GRPC::Unavailable)
      allow(grpc_stub).to receive(:put_log)

      client.put_log(step_run_id: "run", message: "a")
      client.flush_logs

      expect(grpc_stub).not_to have_received(:put_log)
      expect(logger).to have_received(:warn).with(/Failed to send logs to server/)
    end

    it "warns when the engine rejects lines" do
      allow(grpc_stub).to receive(:bulk_put_log)
        .and_return(BulkPutLogResponse.new(rejected_count: 1, rejected_reason: "logs[0]: task run not found"))

      client.put_log(step_run_id: "run", message: "a")
      client.flush_logs

      expect(logger).to have_received(:warn).with("Hatchet rejected 1 of 1 log lines: logs[0]: task run not found")
    end
  end

  describe "#flush_logs" do
    it "returns at once with nothing queued" do
      client.flush_logs(timeout: 0)

      expect(logger).not_to have_received(:warn)
    end

    it "stops waiting after the timeout" do
      hold_first_batch
      client.put_log(step_run_id: "run", message: "a")
      entered.pop

      client.flush_logs(timeout: 0.01)
      expect(logger).to have_received(:warn).with("some log lines were not sent within 0.01s")

      release << true
      client.flush_logs
      expect(batches).to eq([["a"]])
    end
  end
end
