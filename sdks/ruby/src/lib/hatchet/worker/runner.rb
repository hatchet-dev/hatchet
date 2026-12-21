# frozen_string_literal: true

require "concurrent"
require "json"
require "monitor"

module Hatchet
  module WorkerRuntime
    # Executes task actions in a thread pool, managing concurrency slots
    # and context variable propagation.
    #
    # The runner receives actions from the action listener, looks up the
    # corresponding task block, sets up context variables, executes the task,
    # and sends the result back to the dispatcher. For durable tasks, it wires
    # the :class:`DurableContext` up to the shared
    # :class:`DurableEventListener` and per-run
    # :class:`DurableEviction::DurableEvictionManager` when the engine supports
    # eviction.
    #
    # @example
    #   runner = Runner.new(
    #     workflows: [my_workflow],
    #     slots: 10,
    #     dispatcher_client: dispatcher_grpc,
    #     event_client: event_grpc,
    #     logger: logger,
    #     client: hatchet_client,
    #     engine_version: "v0.80.0",
    #     durable_slots: 10,
    #   )
    #   runner.execute(action)
    class Runner
      STARTED_EVENT_RETRY_COUNT = 5
      STARTED_EVENT_STOP = Object.new

      # @param workflows [Array<Workflow, Task>] Registered workflows
      # @param slots [Integer] Maximum concurrent task slots
      # @param dispatcher_client [Hatchet::Clients::Grpc::Dispatcher] gRPC dispatcher client
      # @param event_client [Hatchet::Clients::Grpc::EventClient] gRPC event client
      # @param logger [Logger] Logger instance
      # @param client [Hatchet::Client] The Hatchet client
      # @param engine_version [String, nil] Engine semantic version (from GetVersion)
      # @param durable_slots [Integer, nil] Separate slot count for durable tasks; defaults to ``slots``.
      # @param worker_id [String, nil] Worker ID from registration; stamped onto durable calls that need it.
      def initialize(
        workflows:,
        slots:,
        dispatcher_client:,
        event_client:,
        logger:,
        client:,
        engine_version: nil,
        durable_slots: nil,
        worker_id: nil
      )
        @workflows = workflows
        @slots = slots
        @durable_slots = durable_slots || slots
        @dispatcher_client = dispatcher_client
        @event_client = event_client
        @logger = logger
        @client = client
        @engine_version = engine_version
        @worker_id = worker_id

        @pool = Concurrent::FixedThreadPool.new(slots)
        @semaphore = Concurrent::Semaphore.new(slots)

        @task_map = build_task_map

        @contexts_mu = Monitor.new
        @contexts = {}
        @task_threads = {}
        @step_action_event_queue = Queue.new
        @step_action_event_thread = Thread.new { process_step_action_events }

        @has_durable_tasks = @task_map.values.any?(&:durable)
        @supports_durable_eviction = supports_durable_eviction?

        @durable_event_listener = build_durable_event_listener
        @eviction_manager = nil
        @eviction_manager_mu = Mutex.new
      end

      # @return [WorkerRuntime::DurableEviction::DurableEvictionManager, nil]
      attr_reader :eviction_manager

      # @return [WorkerRuntime::DurableEventListener, nil]
      attr_reader :durable_event_listener

      # Execute an action (task assignment) in the thread pool.
      #
      # @param action [AssignedAction] The action from the dispatcher
      def execute(action)
        ensure_eviction_manager_started(action)

        @semaphore.acquire

        @pool.post do
          execute_task(action)
        ensure
          @semaphore.release
        end
      end

      # Gracefully shutdown the runner.
      #
      # @param timeout [Integer] Seconds to wait for in-progress tasks
      def shutdown(timeout: 30)
        if @eviction_manager
          begin
            @eviction_manager.evict_all_waiting
          rescue StandardError => e
            @logger.warn("Runner: failed to evict waiting durable runs during shutdown: #{e.class}: #{e.message}")
          end
        end

        @pool.shutdown
        @pool.wait_for_termination(timeout)
        stop_step_action_event_thread

        @durable_event_listener&.stop
      end

      private

      def supports_durable_eviction?
        return false unless @engine_version

        !Hatchet::EngineVersion.semver_less_than?(
          @engine_version,
          Hatchet::MinEngineVersion::DURABLE_EVICTION,
        )
      end

      def build_durable_event_listener
        return nil unless @has_durable_tasks && @supports_durable_eviction

        DurableEventListener.new(
          config: @client.config,
          channel: @client.channel,
          logger: @logger,
          on_server_evict: method(:handle_server_evict),
        )
      end

      def ensure_eviction_manager_started(_action)
        return unless @has_durable_tasks
        return unless @supports_durable_eviction

        @durable_event_listener&.ensure_started(@worker_id) if @worker_id
        return if @eviction_manager

        @eviction_manager_mu.synchronize do
          return if @eviction_manager

          @eviction_manager = DurableEviction::DurableEvictionManager.new(
            durable_slots: @durable_slots,
            cancel_local: method(:eviction_cancel_local),
            request_eviction_with_ack: method(:eviction_request_with_ack),
            logger: @logger,
          )
          @eviction_manager.start
        end
      end

      def handle_server_evict(durable_task_external_id, invocation_count)
        return unless @eviction_manager

        @eviction_manager.handle_server_eviction(durable_task_external_id, invocation_count)
      end

      def eviction_cancel_local(action_key)
        thread, ctx = @contexts_mu.synchronize do
          [@task_threads[action_key], @contexts[action_key]]
        end

        if @durable_event_listener && ctx.is_a?(DurableContext)
          @durable_event_listener.cleanup_task_state(ctx.step_run_id, ctx.invocation_count || 1)
        end

        thread&.raise(Hatchet::DurableTaskEvictedError.new)
      end

      def eviction_request_with_ack(action_key, rec)
        return unless @durable_event_listener

        invocation_count = 1
        @contexts_mu.synchronize do
          ctx = @contexts[action_key]
          invocation_count = ctx.invocation_count if ctx.is_a?(DurableContext) && ctx.invocation_count
        end

        @durable_event_listener.send_evict_invocation(
          rec.step_run_id,
          invocation_count,
          reason: rec.eviction_reason,
        )
      end

      def build_task_map
        map = {}

        @workflows.each do |wf|
          if wf.is_a?(Workflow)
            service_name = @client.config.apply_namespace(wf.name.downcase)

            wf.tasks.each do |name, task|
              key = "#{service_name}:#{name}".downcase
              map[key] = task
            end

            map["#{service_name}:on_failure"] = wf.on_failure if wf.on_failure

            map["#{service_name}:on_success"] = wf.on_success if wf.on_success
          elsif wf.is_a?(Task)
            workflow = wf.workflow
            if workflow
              service_name = @client.config.apply_namespace(workflow.name.downcase)
              map["#{service_name}:#{wf.name}".downcase] = wf
            end
          end
        end

        map
      end

      def execute_task(action)
        if batch_action?(action)
          execute_batch_task(action)
          return
        end

        action_key = nil
        prepare_action_execution(action)

        task = find_task(action)
        return unless task

        ctx = build_context(action, task)
        action_key = action_key_for(action)
        configure_durable_context(task, ctx, action, action_key)
        track_action_context(action_key, ctx)
        run_task(action, task, ctx)
      rescue Hatchet::DurableTaskEvictedError => e
        @logger.info("Durable task evicted: #{action.action_id}: #{e.message}")
      rescue NonRetryableError => e
        @logger.error("Non-retryable error in task #{action.action_id}: #{e.message}")
        send_failure(action, e, retryable: false)
      rescue RetryAfterError => e
        @logger.info("Task #{action.action_id} requested a retry in #{e.after}s: #{e.message}")
        warn_retry_after_unsupported(action)
        send_failure(action, e, retryable: true, retry_after_ms: e.after_ms)
      rescue StandardError => e
        @logger.error("Error in task #{action.action_id}: #{e.message}")
        send_failure(action, e, retryable: true)
      ensure
        # CRITICAL: Clean up context vars to prevent leaking to next task
        cleanup_action(action_key) if action_key
        ContextVars.clear
      end

      def prepare_action_execution(action)
        @logger.debug(
          "Runner: received action action_id=#{action.action_id} step_run_id=#{action.task_run_external_id} " \
          "retry_count=#{action.retry_count} durable_invocation_count=#{extract_invocation_count(action)}",
        )
        ContextVars.set(
          workflow_run_id: action.workflow_run_id,
          step_run_id: action.task_run_external_id,
          worker_id: worker_id,
          action_key: action.action_id,
          additional_metadata: parse_metadata(action),
          retry_count: action.retry_count,
        )
        send_started(action)
      end

      def find_task(action)
        task_key = action.action_id.downcase
        task = @task_map[task_key]
        return task if task

        @logger.error("No task found for action: #{task_key}")
        send_failure(action, StandardError.new("No task found for action: #{task_key}"), retryable: false)
        nil
      end

      def build_context(action, task)
        ctx_class = task.durable ? DurableContext : Context
        ctx_class.new(
          workflow_run_id: action.workflow_run_id,
          step_run_id: action.task_run_external_id,
          action: action,
          client: @client,
          dispatcher_client: @dispatcher_client,
          event_client: @event_client,
          additional_metadata: ContextVars.additional_metadata,
          retry_count: action.retry_count,
          parent_outputs: parse_parent_outputs(action),
          worker_id: ContextVars.worker_id,
          payload_encryptor: task.workflow.payload_encryptor,
        )
      end

      def configure_durable_context(task, ctx, action, action_key)
        return unless task.durable && ctx.is_a?(DurableContext)

        ctx.eviction_manager = @eviction_manager
        ctx.action_key = action_key
        ctx.durable_event_listener = @durable_event_listener
        ctx.invocation_count = extract_invocation_count(action)
        ctx.engine_version = @engine_version
        register_durable_run(task, action, action_key, ctx)
      end

      def register_durable_run(task, action, action_key, ctx)
        return unless @eviction_manager && task.eviction_policy

        @eviction_manager.register_run(
          action_key,
          step_run_id: action.task_run_external_id,
          invocation_count: ctx.invocation_count,
          eviction_policy: task.eviction_policy,
        )
      end

      def track_action_context(action_key, ctx)
        @contexts_mu.synchronize do
          @contexts[action_key] = ctx
          @task_threads[action_key] = Thread.current
        end
      end

      def run_task(action, task, ctx)
        input = decrypt_input(task, parse_input(action))
        key_name = output_key_name(task, input)
        ctx.deps = resolve_dependencies(task.deps, input, ctx) if task.deps && !task.deps.empty?
        result = task.call(input, ctx)
        send_result(action, task, result, key_name)
      end

      def output_key_name(task, input)
        task.workflow.payload_encryptor&.get_key_name(input || {})
      end

      def decrypt_input(task, input)
        workflow = task.workflow

        if workflow.encrypt_payloads && !input.nil? && input != {} && !PayloadEncryptor.encrypted_payload?(input)
          @logger.warn(
            "`#{workflow.name}` sets `encrypt_payloads: true`, but this run's input was sent in plain text. " \
            "Only inputs sent through a workflow or task object declared with `encrypt_payloads: true` are encrypted.",
          )
        end

        PayloadEncryptor.decrypt_payload_if_encrypted(input, workflow.payload_encryptor)
      end

      def batch_action?(action)
        action.respond_to?(:action_type) && action.action_type == :START_BATCH
      end

      # Handles a START_BATCH action: invokes the registered batch task block once with
      # every buffered item, then reports completion/failure back per-member (or, for
      # broadcast batch tasks, the same result for every member) via send_batch_action_event.
      def execute_batch_task(action)
        task_key = action.action_id.downcase
        task = @task_map[task_key]

        unless task
          @logger.error("No task found for action: #{task_key}")
          return
        end

        batch_items = parse_batch_items(action)
        send_batch_started(action, batch_items.keys)

        ctx = build_context(action, task)

        begin
          inputs = batch_items.transform_values { |input| decrypt_input(task, input) }
          key_names = inputs.transform_values { |input| output_key_name(task, input) }
          result = task.call(inputs, ctx)

          # If the handler cancelled the batch (ctx.cancel), a CANCELLED batch event
          # covering every member was already sent from within cancel itself. Don't also
          # send a COMPLETED event for the same members afterward.
          send_batch_result(action, task, batch_items, result, key_names) unless ctx.cancelled?
        rescue StandardError => e
          @logger.error("Error in batch task #{action.action_id}: #{e.message}")
          send_batch_failure_for_all(action, batch_items.keys, e)
        end
      ensure
        ContextVars.clear
      end

      def send_batch_started(action, member_ids)
        items = member_ids.map { |id| { task_run_external_id: id } }
        @dispatcher_client.send_batch_action_event(action: action, event_type: :STEP_EVENT_TYPE_STARTED, items: items)
      rescue StandardError => e
        @logger.warn("Failed to send batch STARTED event: #{e.message}")
      end

      def send_batch_result(action, task, batch_items, result, key_names)
        if task.batch.broadcast_output
          payloads_by_key_name = key_names.values.uniq.to_h do |key_name|
            [key_name, serialize_output(task, result.nil? ? {} : result, key_name)]
          end
          items = key_names.map { |id, key_name| { task_run_external_id: id, event_payload: payloads_by_key_name[key_name] } }
          @dispatcher_client.send_batch_action_event(action: action, event_type: :STEP_EVENT_TYPE_COMPLETED, items: items)
          return
        end

        unless result.is_a?(Hash)
          send_batch_failure_for_all(
            action, batch_items.keys,
            StandardError.new("batch task handler must return a Hash keyed by batch member id"),
          )
          return
        end

        missing = batch_items.keys - result.keys
        extra = result.keys - batch_items.keys

        if !missing.empty? || !extra.empty?
          send_batch_failure_for_all(
            action, batch_items.keys,
            StandardError.new("batch task handler result keys do not match batch member ids (missing=#{missing}, extra=#{extra})"),
          )
          return
        end

        completed_items = []
        failed_items = []

        result.each do |id, value|
          completed_items << { task_run_external_id: id, event_payload: serialize_output(task, value, key_names.fetch(id)) }
        rescue StandardError => e
          failed_items << { task_run_external_id: id, event_payload: JSON.generate({ "error" => e.message }) }
        end

        unless completed_items.empty?
          @dispatcher_client.send_batch_action_event(action: action, event_type: :STEP_EVENT_TYPE_COMPLETED, items: completed_items)
        end

        return if failed_items.empty?

        @dispatcher_client.send_batch_action_event(action: action, event_type: :STEP_EVENT_TYPE_FAILED, items: failed_items)
      end

      def send_batch_failure_for_all(action, member_ids, error)
        payload = JSON.generate({ "error" => error.message })
        failure = { should_not_retry: true }

        if error.is_a?(RetryAfterError)
          warn_retry_after_unsupported(action)
          failure = { should_not_retry: false, retry_after_ms: error.after_ms }
        end

        items = member_ids.map { |id| { task_run_external_id: id, event_payload: payload, **failure } }
        @dispatcher_client.send_batch_action_event(action: action, event_type: :STEP_EVENT_TYPE_FAILED, items: items)
      end

      def parse_batch_items(action)
        raw = action.respond_to?(:action_payload) ? action.action_payload : nil
        return {} if raw.nil? || raw.to_s.empty?

        parsed = JSON.parse(raw)
        return {} unless parsed.is_a?(Hash)

        parsed.each_with_object({}) do |(id, item), acc|
          acc[id] = item.is_a?(Hash) && item["payload"].is_a?(Hash) ? (item["payload"]["input"] || {}) : {}
        end
      rescue JSON::ParserError
        {}
      end

      def action_key_for(action)
        "#{action.task_run_external_id}/#{action.retry_count}"
      end

      def extract_invocation_count(action)
        value = action.respond_to?(:durable_task_invocation_count) ? action.durable_task_invocation_count : nil
        value.nil? || value.zero? ? 1 : value
      end

      def worker_id
        @dispatcher_client.respond_to?(:worker_id) ? @dispatcher_client.worker_id : ""
      end

      def cleanup_action(action_key)
        ctx = @contexts_mu.synchronize do
          @task_threads.delete(action_key)
          @contexts.delete(action_key)
        end

        if @durable_event_listener && ctx.is_a?(DurableContext)
          @durable_event_listener.cleanup_task_state(ctx.step_run_id, ctx.invocation_count || 1)
        end

        @eviction_manager&.unregister_run(action_key)
      end

      def send_started(action)
        @step_action_event_queue << action
      end

      def process_step_action_events
        loop do
          action = @step_action_event_queue.pop
          break if action.equal?(STARTED_EVENT_STOP)

          send_started_with_retry(action)
        end
      rescue ClosedQueueError
        nil
      end

      def send_started_with_retry(action)
        attempt = 1

        loop do
          @dispatcher_client.send_step_action_event(
            action: action,
            event_type: :STEP_EVENT_TYPE_STARTED,
            payload: "{}",
            retry_count: action.retry_count,
          )
          return
        rescue StandardError => e
          @logger.warn(
            "Failed to send STARTED event (#{attempt}/#{STARTED_EVENT_RETRY_COUNT}): #{e.message}",
          )
          raise e if attempt >= STARTED_EVENT_RETRY_COUNT

          sleep started_event_backoff_seconds(attempt)
          attempt += 1
        end
      end

      def started_event_backoff_seconds(attempt)
        base = 0.1
        jitter = rand * base
        [((base * (2**attempt)) + jitter), 1.0].min
      end

      def stop_step_action_event_thread
        return unless @step_action_event_thread

        @step_action_event_queue << STARTED_EVENT_STOP
        @step_action_event_thread.join(5)
      rescue StandardError
        nil
      end

      def send_result(action, task, result, key_name)
        payload = result.nil? ? "{}" : serialize_output(task, result, key_name)

        @dispatcher_client.send_step_action_event(
          action: action,
          event_type: :STEP_EVENT_TYPE_COMPLETED,
          payload: payload,
          retry_count: action.retry_count,
        )
      end

      def serialize_output(task, output, key_name)
        payload_encryptor = task.workflow.payload_encryptor
        return JSON.generate(output) if payload_encryptor.nil?

        begin
          serialized_output = JSON.generate(output)
        rescue StandardError => e
          # The error message can quote the value it failed on, and failure messages are sent to the engine in plain text.
          raise Error,
                "Failed to serialize task output: #{e.class}. The message is omitted because the payload is encrypted.",
                cause: nil
        end

        begin
          JSON.generate(payload_encryptor.encrypt(serialized_output, key_name))
        rescue StandardError => e
          raise Error, "Failed to encrypt task output: #{e.message}"
        end
      end

      def send_failure(action, error, retryable:, retry_after_ms: nil)
        payload = JSON.generate({ "error" => error.message })

        @dispatcher_client.send_step_action_event(
          action: action,
          event_type: :STEP_EVENT_TYPE_FAILED,
          payload: payload,
          retry_count: action.retry_count,
          should_not_retry: !retryable,
          retry_after_ms: retry_after_ms,
        )
      end

      def warn_retry_after_unsupported(action)
        return if @engine_version && !EngineVersion.semver_less_than?(@engine_version, MinEngineVersion::RETRY_AFTER)

        @logger.warn(
          "RetryAfterError requires engine #{MinEngineVersion::RETRY_AFTER} or newer " \
          "(engine reports #{@engine_version || "unknown"}). Task #{action.action_id} raised it, so the engine " \
          "will handle the failure with the task's retry policy instead of the requested delay.",
        )
      end

      # Resolve task dependencies in two passes:
      # 1. Simple deps (2-arg lambdas: input, ctx)
      # 2. Composite deps (3-arg lambdas: input, ctx, resolved_deps)
      def resolve_dependencies(deps_hash, input, ctx)
        resolved = {}
        deferred = {}

        deps_hash.each do |name, dep_fn|
          if dep_fn.arity.abs <= 2
            resolved[name] = dep_fn.call(input, ctx)
          else
            deferred[name] = dep_fn
          end
        end

        deferred.each do |name, dep_fn|
          resolved[name] = dep_fn.call(input, ctx, resolved)
        end

        resolved
      end

      def parse_metadata(action)
        raw = action.respond_to?(:additional_metadata) ? action.additional_metadata : nil
        return {} if raw.nil? || raw.to_s.empty?

        JSON.parse(raw)
      rescue JSON::ParserError
        {}
      end

      def parse_parent_outputs(action)
        raw = action.respond_to?(:action_payload) ? action.action_payload : nil
        return {} if raw.nil? || raw.to_s.empty?

        parsed = JSON.parse(raw)
        parsed.is_a?(Hash) && parsed.key?("parents") ? parsed["parents"] : {}
      rescue JSON::ParserError
        {}
      end

      def parse_input(action)
        raw = action.respond_to?(:action_payload) ? action.action_payload : nil
        return {} if raw.nil? || raw.to_s.empty?

        parsed = JSON.parse(raw)
        parsed.is_a?(Hash) && parsed.key?("input") ? parsed["input"] : parsed
      rescue JSON::ParserError
        {}
      end
    end
  end
end
