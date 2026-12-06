# frozen_string_literal: true

require "grpc"
require "json"
require "google/protobuf/timestamp_pb"

module Hatchet
  module Clients
    module Grpc
      # gRPC client for the Hatchet Events service.
      #
      # Handles pushing events, bulk events, logs, and stream events via gRPC.
      # Uses the generated EventsService::Stub from events.proto on the shared channel.
      #
      # @example
      #   event_client = EventClient.new(config: hatchet_config, channel: channel)
      #   event_client.push(key: "user:create", payload: { "name" => "Alice" })
      class EventClient
        MAX_LOG_MESSAGE_LENGTH = 10_000

        # the most log lines one BulkPutLog request carries
        MAX_LOG_BATCH_LINES = 100

        # well under gRPC's default 4 MiB message limit; a larger line still goes out on its own
        MAX_LOG_BATCH_BYTES = 3 * 1024 * 1024

        # lines waiting to be sent; a line that finds the queue full is dropped
        MAX_QUEUED_LOGS = 1000

        LOG_SEND_TIMEOUT_SECONDS = 30

        QueuedLog = Struct.new(:request, :bytes)

        # @param config [Hatchet::Config] The Hatchet configuration
        # @param channel [GRPC::Core::Channel] Shared gRPC channel
        def initialize(config:, channel:)
          @config = config
          @logger = config.logger
          @channel = channel
          @stub = nil

          @log_mutex = Mutex.new
          @log_queue = []
          # set while a thread is sending lines; it stops at an empty queue
          @log_draining = false
          @logs_idle = ConditionVariable.new
          # set once the engine answers BulkPutLog as unimplemented: it predates batching
          @bulk_put_log_unsupported = false
        end

        # Push an event via gRPC.
        #
        # @param key [String] Event key (will be namespaced)
        # @param payload [Hash] Event payload
        # @param additional_metadata [Hash, nil] Additional metadata
        # @param priority [Integer, nil] Event priority
        # @param scope [String, nil] Event scope
        # @param namespace [String, nil] Optional namespace override
        # @return [Event] Push response
        def push(key:, payload:, additional_metadata: nil, priority: nil, scope: nil, namespace: nil)
          ensure_connected!

          now = Time.now
          timestamp = Google::Protobuf::Timestamp.new(
            seconds: now.to_i,
            nanos: now.nsec,
          )

          namespaced_key = @config.apply_namespace(key, namespace_override: namespace)

          request_args = {
            key: namespaced_key,
            payload: JSON.generate(payload),
            event_timestamp: timestamp,
          }

          if additional_metadata
            request_args[:additional_metadata] = if additional_metadata.is_a?(String)
                                                   additional_metadata
                                                 else
                                                   JSON.generate(additional_metadata)
                                                 end
          end

          request_args[:priority] = priority if priority
          request_args[:scope] = scope if scope

          request = ::PushEventRequest.new(**request_args)
          ServerRetryDelay.call { @stub.push(request, metadata: @config.auth_metadata) }
        end

        # Push multiple events via gRPC.
        #
        # @param events [Array<Hash>] Array of event hashes with :key, :payload, :additional_metadata, :priority, :scope
        # @param namespace [String, nil] Optional namespace override applied to all events
        # @return [Events] Bulk push response
        def bulk_push(events, namespace: nil)
          ensure_connected!

          now = Time.now
          timestamp = Google::Protobuf::Timestamp.new(
            seconds: now.to_i,
            nanos: now.nsec,
          )

          items = events.map do |e|
            request_args = {
              key: @config.apply_namespace(e[:key], namespace_override: namespace),
              payload: JSON.generate(e[:payload] || {}),
              event_timestamp: timestamp,
            }

            if e[:additional_metadata]
              request_args[:additional_metadata] = if e[:additional_metadata].is_a?(String)
                                                     e[:additional_metadata]
                                                   else
                                                     JSON.generate(e[:additional_metadata])
                                                   end
            end

            request_args[:priority] = e[:priority] if e[:priority]
            request_args[:scope] = e[:scope] if e[:scope]

            ::PushEventRequest.new(**request_args)
          end

          request = ::BulkPushEventRequest.new(events: items)
          ServerRetryDelay.call { @stub.bulk_push(request, metadata: @config.auth_metadata) }
        end

        # Queue a log message for a task run and return at once. Lines queued
        # while a request is in flight go out together in the next BulkPutLog request.
        #
        # @param step_run_id [String] The task run external ID
        # @param message [String] Log message (truncated to 10K chars)
        # @return [void]
        def put_log(step_run_id:, message:)
          ensure_connected!

          now = Time.now
          timestamp = Google::Protobuf::Timestamp.new(
            seconds: now.to_i,
            nanos: now.nsec,
          )

          truncated_message = message.length > MAX_LOG_MESSAGE_LENGTH ? message[0...MAX_LOG_MESSAGE_LENGTH] : message

          request = ::PutLogRequest.new(
            task_run_external_id: step_run_id,
            created_at: timestamp,
            message: truncated_message,
          )

          @log_mutex.synchronize do
            if @log_queue.length >= MAX_QUEUED_LOGS
              @logger.warn("log queue is full, dropping log message")
              return
            end

            @log_queue << QueuedLog.new(request, ::PutLogRequest.encode(request).bytesize)
            unless @log_draining
              @log_draining = true
              Thread.new { drain_logs }
            end
          end

          nil
        end

        # Wait until every queued log line has been sent, or +timeout+ passes.
        #
        # @param timeout [Numeric] Seconds to wait
        # @return [void]
        def flush_logs(timeout: 5)
          deadline = monotonic_now + timeout

          @log_mutex.synchronize do
            while @log_draining
              remaining = deadline - monotonic_now
              unless remaining.positive?
                @logger.warn("some log lines were not sent within #{timeout}s")
                return
              end

              @logs_idle.wait(@log_mutex, remaining)
            end
          end

          nil
        end

        # Put a stream event for real-time streaming.
        #
        # @param step_run_id [String] The task run external ID
        # @param data [String] Stream data chunk (sent as bytes)
        # @return [PutStreamEventResponse]
        def put_stream(step_run_id:, data:)
          ensure_connected!

          now = Time.now
          timestamp = Google::Protobuf::Timestamp.new(
            seconds: now.to_i,
            nanos: now.nsec,
          )

          # The message field in PutStreamEventRequest is bytes
          message_bytes = data.is_a?(String) ? data.b : data.to_s.b

          request = ::PutStreamEventRequest.new(
            task_run_external_id: step_run_id,
            created_at: timestamp,
            message: message_bytes,
          )

          @stub.put_stream_event(request, metadata: @config.auth_metadata)
        end

        # Close the connection.
        def close
          @stub = nil
        end

        private

        def monotonic_now
          Process.clock_gettime(Process::CLOCK_MONOTONIC)
        end

        def drain_logs
          while (batch = next_log_batch)
            send_logs(batch)
          end
        end

        # the next request's lines, or nil once the queue is empty
        def next_log_batch
          @log_mutex.synchronize do
            if @log_queue.empty?
              @log_draining = false
              @logs_idle.broadcast
              return nil
            end

            @log_queue.shift(fitting_logs).map(&:request)
          end
        end

        # always at least one, so an oversized line still goes out on its own
        def fitting_logs
          total = 0
          count = 0

          while count < @log_queue.length && count < MAX_LOG_BATCH_LINES
            nxt = @log_queue[count].bytes
            break if count.positive? && total + nxt > MAX_LOG_BATCH_BYTES

            total += nxt
            count += 1
          end

          count
        end

        # sends lines as one request, or one request per line to an engine that predates BulkPutLog
        def send_logs(requests)
          unless @bulk_put_log_unsupported
            begin
              res = @stub.bulk_put_log(
                ::BulkPutLogRequest.new(logs: requests),
                metadata: @config.auth_metadata,
                deadline: Time.now + LOG_SEND_TIMEOUT_SECONDS,
              )
              if res.rejected_count.positive?
                @logger.warn("Hatchet rejected #{res.rejected_count} of #{requests.length} log lines: #{res.rejected_reason}")
              end
              return
            rescue StandardError => e
              unless e.is_a?(GRPC::Unimplemented)
                @logger.warn("Failed to send logs to server: #{e.message}")
                return
              end
              # nothing was stored, so the lines go out again below
              @bulk_put_log_unsupported = true
            end
          end

          requests.each do |request|
            @stub.put_log(request, metadata: @config.auth_metadata, deadline: Time.now + LOG_SEND_TIMEOUT_SECONDS)
          rescue StandardError => e
            @logger.warn("Failed to send log to server: #{e.message}")
          end
        end

        def ensure_connected!
          return if @stub

          @stub = ::EventsService::Stub.new(
            @config.host_port,
            nil,
            channel_override: @channel,
          )

          @logger.debug("Events gRPC stub connected via shared channel")
        end
      end
    end
  end
end
