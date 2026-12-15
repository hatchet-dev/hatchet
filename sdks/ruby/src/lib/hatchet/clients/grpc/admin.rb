# frozen_string_literal: true

require "json"
require "google/protobuf/timestamp_pb"
require "google/rpc/status_pb"

module Hatchet
  module Clients
    module Grpc
      # gRPC client for the Hatchet Admin service (workflow registration & triggering).
      #
      # Uses two stubs on the shared channel:
      # - V1::AdminService::Stub (v1) for: PutWorkflow, GetRunDetails, CancelTasks, ReplayTasks
      # - WorkflowService::Stub (v0) for: TriggerWorkflow, BulkTriggerWorkflow, ScheduleWorkflow, PutRateLimit
      #
      # The v0 WorkflowService is retained for triggering because it supports
      # parent-child linking fields that the v1 TriggerWorkflowRun does not expose.
      #
      # @example
      #   admin = Admin.new(config: hatchet_config, channel: channel)
      #   admin.put_workflow(workflow.to_proto(config))
      #   ref = admin.trigger_workflow("MyWorkflow", input: { "key" => "value" })
      class Admin
        BULK_TRIGGER_BATCH_SIZE = 1000

        # @param config [Hatchet::Config] The Hatchet configuration
        # @param channel [GRPC::Core::Channel] Shared gRPC channel
        def initialize(config:, channel:)
          @config = config
          @logger = config.logger
          @channel = channel
          @v0_stub = nil
          @v1_stub = nil
        end

        # Register a workflow definition with the server via v1 AdminService.
        #
        # @param workflow_proto [V1::CreateWorkflowVersionRequest] The workflow proto
        # @return [V1::CreateWorkflowVersionResponse] Registration response
        def put_workflow(workflow_proto)
          ensure_connected!

          response = @v1_stub.put_workflow(workflow_proto, metadata: @config.auth_metadata)
          @logger.debug("Registered workflow: #{workflow_proto.name}")
          response
        end

        # Register a dynamic DAG via v1 AdminService. Replaces an existing dynamic DAG with the same name, and raises if the name belongs to any other workflow.
        #
        # @param workflow_proto [V1::CreateWorkflowVersionRequest] The DAG proto
        # @return [V1::DynamicDag] The DAG as Hatchet stored it, with its workflow id
        def create_dynamic_dag(workflow_proto)
          ensure_connected!

          @v1_stub.create_dynamic_dag(workflow_proto, metadata: @config.auth_metadata)
        end

        # Get a dynamic DAG by its workflow id via v1 AdminService.
        #
        # @param workflow_id [String] The workflow id returned when the DAG was created
        # @return [V1::DynamicDag] The DAG, with its workflow id
        def get_dynamic_dag(workflow_id)
          ensure_connected!

          @v1_stub.get_dynamic_dag(
            ::V1::GetDynamicDagRequest.new(workflow_id: workflow_id),
            metadata: @config.auth_metadata,
          )
        end

        # Trigger a workflow run via v0 WorkflowService.
        #
        # @param workflow_name [String] The workflow name (will be namespaced)
        # @param input [Hash] Workflow input
        # @param options [Hash] Trigger options
        # @option options [String] :parent_id Parent workflow run ID
        # @option options [String] :parent_task_run_external_id Parent step run ID
        # @option options [Integer] :child_index Child workflow index
        # @option options [String] :child_key Child workflow key
        # @option options [Hash] :additional_metadata Additional metadata
        # @option options [String] :desired_worker_id Desired worker for sticky dispatch
        # @option options [Integer] :priority Priority value
        # @return [String] The workflow run ID
        # @raise [DedupeViolationError] If a deduplication violation occurs
        def trigger_workflow(workflow_name, input: {}, options: {})
          ensure_connected!

          name = @config.apply_namespace(workflow_name)

          request_args = {
            name: name,
            input: JSON.generate(input),
          }

          request_args[:parent_id] = options[:parent_id] if options[:parent_id]
          request_args[:parent_task_run_external_id] = options[:parent_task_run_external_id] if options[:parent_task_run_external_id]
          request_args[:child_index] = options[:child_index] if options[:child_index]
          request_args[:child_key] = options[:child_key] if options[:child_key]
          request_args[:desired_worker_id] = options[:desired_worker_id] if options[:desired_worker_id]
          request_args[:priority] = options[:priority] if options[:priority]

          if options[:additional_metadata]
            request_args[:additional_metadata] = if options[:additional_metadata].is_a?(String)
                                                   options[:additional_metadata]
                                                 else
                                                   JSON.generate(options[:additional_metadata])
                                                 end
          end

          if options[:desired_worker_labels]
            request_args[:desired_worker_labels] = build_trigger_worker_labels(options[:desired_worker_labels])
          end

          request = ::V1::TriggerWorkflowRequest.new(**request_args)

          begin
            response = ServerRetryDelay.call { @v0_stub.trigger_workflow(request, metadata: @config.auth_metadata) }
            response.workflow_run_id
          rescue ::GRPC::AlreadyExists => e
            run_id = extract_idempotency_run_id(e)
            raise(IdempotencyCollisionError, run_id) if run_id

            raise DedupeViolationError, "Deduplication violation: #{e.message}"
          rescue ::GRPC::ResourceExhausted => e
            raise ResourceExhaustedError, e.message
          rescue ::GRPC::BadStatus => e
            raise Error, "gRPC error triggering workflow: #{e.class}: #{e.message}"
          end
        end

        # Trigger multiple workflow runs in bulk via v0 WorkflowService.
        #
        # Automatically batches requests in groups of 1000.
        #
        # @param workflow_name [String] The workflow name (will be namespaced)
        # @param items [Array<Hash>] Array of { input:, options: } items
        # @return [Array<String>] Array of workflow run IDs
        # @raise [BulkTriggerIdempotencyCollisionError] If any runs collide on idempotency keys
        def bulk_trigger_workflow(workflow_name, items)
          ensure_connected!

          name = @config.apply_namespace(workflow_name)

          requests = items.map do |item|
            input = item[:input] || {}
            opts = item[:options] || {}

            request_args = {
              name: name,
              input: JSON.generate(input),
            }

            request_args[:parent_id] = opts[:parent_id] if opts[:parent_id]
            request_args[:parent_task_run_external_id] = opts[:parent_task_run_external_id] if opts[:parent_task_run_external_id]
            request_args[:child_index] = opts[:child_index] if opts[:child_index]
            request_args[:child_key] = opts[:child_key] if opts[:child_key]
            request_args[:desired_worker_id] = opts[:desired_worker_id] if opts[:desired_worker_id]
            request_args[:priority] = opts[:priority] if opts[:priority]

            if opts[:additional_metadata]
              request_args[:additional_metadata] = if opts[:additional_metadata].is_a?(String)
                                                     opts[:additional_metadata]
                                                   else
                                                     JSON.generate(opts[:additional_metadata])
                                                   end
            end

            request_args[:desired_worker_labels] = build_trigger_worker_labels(opts[:desired_worker_labels]) if opts[:desired_worker_labels]

            ::V1::TriggerWorkflowRequest.new(**request_args)
          end

          # Batch in groups of BULK_TRIGGER_BATCH_SIZE
          all_run_ids = []
          begin
            requests.each_slice(BULK_TRIGGER_BATCH_SIZE) do |batch|
              bulk_request = ::BulkTriggerWorkflowRequest.new(workflows: batch)
              response = ServerRetryDelay.call { @v0_stub.bulk_trigger_workflow(bulk_request, metadata: @config.auth_metadata) }
              all_run_ids.concat(response.workflow_run_ids.to_a)
            end
          rescue ::GRPC::AlreadyExists => e
            collision = extract_bulk_trigger_idempotency_collision(e)

            raise collision if collision

            raise Error, "gRPC error triggering bulk workflow: #{e.class}: #{e.message}"
          rescue ::GRPC::ResourceExhausted => e
            raise ResourceExhaustedError, e.message
          rescue ::GRPC::BadStatus => e
            raise Error, "gRPC error triggering bulk workflow: #{e.class}: #{e.message}"
          end

          all_run_ids
        end

        # Schedule a workflow for future execution via v0 WorkflowService.
        #
        # @param workflow_name [String] The workflow name (will be namespaced)
        # @param run_at [Time] When to run
        # @param input [Hash] Workflow input
        # @param options [Hash] Trigger options
        # @return [WorkflowVersion] Schedule response
        # @raise [DedupeViolationError] If a deduplication violation occurs
        def schedule_workflow(workflow_name, run_at:, input: {}, options: {})
          ensure_connected!

          name = @config.apply_namespace(workflow_name)

          schedule_timestamp = Google::Protobuf::Timestamp.new(
            seconds: run_at.to_i,
            nanos: run_at.respond_to?(:nsec) ? run_at.nsec : 0,
          )

          request_args = {
            name: name,
            schedules: [schedule_timestamp],
            input: JSON.generate(input),
          }

          request_args[:parent_id] = options[:parent_id] if options[:parent_id]
          request_args[:parent_task_run_external_id] = options[:parent_task_run_external_id] if options[:parent_task_run_external_id]
          request_args[:child_index] = options[:child_index] if options[:child_index]
          request_args[:child_key] = options[:child_key] if options[:child_key]
          request_args[:priority] = options[:priority] if options[:priority]

          if options[:additional_metadata]
            request_args[:additional_metadata] = if options[:additional_metadata].is_a?(String)
                                                   options[:additional_metadata]
                                                 else
                                                   JSON.generate(options[:additional_metadata])
                                                 end
          end

          request = ::ScheduleWorkflowRequest.new(**request_args)

          begin
            @v0_stub.schedule_workflow(request, metadata: @config.auth_metadata)
          rescue ::GRPC::AlreadyExists => e
            raise DedupeViolationError, "Deduplication violation: #{e.message}"
          rescue ::GRPC::ResourceExhausted => e
            raise ResourceExhaustedError, e.message
          rescue ::GRPC::BadStatus => e
            raise Error, "gRPC error scheduling workflow: #{e.class}: #{e.message}"
          end
        end

        # Get run details via v1 AdminService.
        #
        # @param external_id [String] The workflow run external ID
        # @return [V1::GetRunDetailsResponse]
        def get_run_details(external_id:)
          ensure_connected!

          request = ::V1::GetRunDetailsRequest.new(external_id: external_id)
          @v1_stub.get_run_details(request, metadata: @config.auth_metadata)
        end

        # Put a rate limit via v0 WorkflowService.
        #
        # @param key [String] Rate limit key
        # @param limit [Integer] Rate limit value
        # @param duration [Symbol] Rate limit duration enum
        # @return [PutRateLimitResponse]
        def put_rate_limit(key:, limit:, duration:)
          ensure_connected!

          request = ::PutRateLimitRequest.new(
            key: key,
            limit: limit,
            duration: duration,
          )

          @v0_stub.put_rate_limit(request, metadata: @config.auth_metadata)
        end

        # Pause a rate limit key via v0 WorkflowService.
        #
        # @param key [String] Rendered rate limit key
        # @param until_time [Time] Time to pause the key until
        # @return [Time] The time the key is paused until
        def pause_rate_limit(key:, until_time:)
          ensure_connected!

          until_time = until_time.to_time

          request = ::PauseRateLimitRequest.new(
            key: key,
            paused_until: Google::Protobuf::Timestamp.new(seconds: until_time.to_i, nanos: until_time.nsec),
          )

          response = @v0_stub.pause_rate_limit(request, metadata: @config.auth_metadata)

          Time.at(response.paused_until.seconds, response.paused_until.nanos, :nsec).utc
        end

        # Close the connection.
        def close
          @v0_stub = nil
          @v1_stub = nil
        end

        COMPARATOR_MAP = {
          equal: :EQUAL, not_equal: :NOT_EQUAL,
          greater_than: :GREATER_THAN, greater_than_or_equal: :GREATER_THAN_OR_EQUAL,
          less_than: :LESS_THAN, less_than_or_equal: :LESS_THAN_OR_EQUAL,
        }.freeze

        private

        def build_trigger_worker_labels(labels)
          labels.each_with_object({}) do |(k, v), map|
            dwl = case v
                  when Hatchet::DesiredWorkerLabel
                    dwl_args = {}
                    if v.value.is_a?(Integer)
                      dwl_args[:int_value] = v.value
                    else
                      dwl_args[:str_value] = v.value.to_s
                    end
                    dwl_args[:required] = v.required
                    dwl_args[:weight] = v.weight if v.weight
                    dwl_args[:comparator] = COMPARATOR_MAP[v.comparator] || :EQUAL
                    ::V1::DesiredWorkerLabels.new(**dwl_args)
                  when Hash
                    dwl_args = {}
                    dwl_args[:str_value] = v[:str_value].to_s if v[:str_value]
                    dwl_args[:int_value] = v[:int_value] if v[:int_value]
                    dwl_args[:required] = v[:required] if v.key?(:required)
                    dwl_args[:weight] = v[:weight] if v[:weight]
                    dwl_args[:comparator] = COMPARATOR_MAP[v[:comparator]] || :EQUAL if v[:comparator]
                    ::V1::DesiredWorkerLabels.new(**dwl_args)
                  when Integer
                    ::V1::DesiredWorkerLabels.new(int_value: v)
                  else
                    ::V1::DesiredWorkerLabels.new(str_value: v.to_s)
                  end
            map[k.to_s] = dwl
          end
        end

        def extract_idempotency_run_id(grpc_error)
          status_bin = grpc_error.to_status.metadata&.[]("grpc-status-details-bin")
          return nil unless status_bin

          rpc_status = Google::Rpc::Status.decode(status_bin.b)
          rpc_status.details.each do |any|
            next unless any.type_url.include?("IdempotencyCollisionError") &&
                        !any.type_url.include?("BulkTriggerIdempotencyCollisionError")

            return ::V1::IdempotencyCollisionError.decode(any.value).existing_run_external_id
          end
          nil
        rescue StandardError
          nil
        end

        def extract_bulk_trigger_idempotency_collision(grpc_error)
          status_bin = grpc_error.to_status.metadata&.[]("grpc-status-details-bin")
          return nil unless status_bin

          rpc_status = Google::Rpc::Status.decode(status_bin.b)
          rpc_status.details.each do |any|
            next unless any.type_url.include?("BulkTriggerIdempotencyCollisionError")

            successful_ids, collisions = decode_bulk_trigger_collision_bytes(any.value)
            return BulkTriggerIdempotencyCollisionError.new(
              successful_workflow_run_external_ids: successful_ids,
              collisions: collisions,
            )
          end
          nil
        rescue StandardError
          nil
        end

        # Manually decode a BulkTriggerIdempotencyCollisionError proto message.
        # Field 1 (repeated string): successful_workflow_run_external_ids
        # Field 2 (repeated message): collisions (each is an IdempotencyCollisionError)
        def decode_bulk_trigger_collision_bytes(bytes)
          successful_ids = []
          collisions = []
          data = bytes.b
          pos = 0

          while pos < data.bytesize
            tag, bytes_read = decode_proto_varint(data, pos)
            pos += bytes_read
            field_number = tag >> 3
            wire_type = tag & 0x7

            case wire_type
            when 2
              len, bytes_read = decode_proto_varint(data, pos)
              pos += bytes_read
              field_bytes = data.byteslice(pos, len)
              pos += len

              if field_number == 1
                successful_ids << field_bytes.force_encoding("UTF-8")
              elsif field_number == 2
                proto = ::V1::IdempotencyCollisionError.decode(field_bytes)
                collisions << IdempotencyCollisionError.new(proto.existing_run_external_id)
              end
            when 0
              _, bytes_read = decode_proto_varint(data, pos)
              pos += bytes_read
            when 5
              pos += 4
            when 1
              pos += 8
            else
              break
            end
          end

          [successful_ids, collisions]
        rescue StandardError
          [[], []]
        end

        def decode_proto_varint(data, pos)
          result = 0
          shift = 0
          bytes_read = 0
          loop do
            byte = data.getbyte(pos + bytes_read)
            return [result, bytes_read] if byte.nil?

            bytes_read += 1
            result |= (byte & 0x7f) << shift
            shift += 7
            break if byte.nobits?(0x80)
          end
          [result, bytes_read]
        end

        def ensure_connected!
          return if @v0_stub && @v1_stub

          @v0_stub = ::WorkflowService::Stub.new(
            @config.host_port,
            nil,
            channel_override: @channel,
          )

          @v1_stub = ::V1::AdminService::Stub.new(
            @config.host_port,
            nil,
            channel_override: @channel,
          )

          @logger.debug("Admin gRPC stubs (v0 + v1) connected via shared channel")
        end
      end
    end
  end
end
