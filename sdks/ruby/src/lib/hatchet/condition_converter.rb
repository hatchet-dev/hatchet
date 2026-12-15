# frozen_string_literal: true

require "securerandom"

module Hatchet
  # Shared logic for converting condition objects into protobuf messages.
  #
  # Used by both Task (for workflow registration) and DurableContext (for
  # runtime durable event registration) to avoid duplicating the condition
  # processing logic.
  module ConditionConverter
    module_function

    # Convert a task's wait_for, skip_if, and cancel_if conditions into a TaskConditions proto.
    #
    # @param wait_for [Array, nil] Conditions that must be met before the task runs
    # @param skip_if [Array, nil] Conditions that skip the task
    # @param cancel_if [Array, nil] Conditions that cancel the task
    # @param config [Hatchet::Config, nil] Config for namespace resolution
    # @return [V1::TaskConditions, nil] nil when there are no conditions
    def build_task_conditions_proto(wait_for:, skip_if:, cancel_if: [], config: nil)
      sleep_conditions = []
      user_event_conditions = []
      parent_override_conditions = []

      { QUEUE: wait_for, SKIP: skip_if, CANCEL: cancel_if }.each do |action, conditions|
        (conditions || []).each do |cond|
          convert_condition(cond, action: action, sleep_conditions: sleep_conditions,
                                  user_event_conditions: user_event_conditions,
                                  parent_override_conditions: parent_override_conditions,
                                  proto_method: :to_proto, proto_arg: action, config: config,)
        end
      end

      return nil if sleep_conditions.empty? && user_event_conditions.empty? && parent_override_conditions.empty?

      ::V1::TaskConditions.new(
        sleep_conditions: sleep_conditions,
        user_event_conditions: user_event_conditions,
        parent_override_conditions: parent_override_conditions,
      )
    end

    # Convert a single condition into the appropriate protobuf message and
    # append it to the provided accumulator arrays.
    #
    # @param cond [Object] The condition (SleepCondition, UserEventCondition, ParentCondition, OrCondition, Hash, or duck-typed)
    # @param action [Symbol] Proto action (:QUEUE, :SKIP, or :CANCEL)
    # @param sleep_conditions [Array] Accumulator for sleep condition protos
    # @param user_event_conditions [Array] Accumulator for user event condition protos
    # @param or_group_id [String, nil] Shared OR group ID (defaults to a new UUID)
    # @param readable_data_key [String, nil] Override for Hash readable_data_key (used by durable context)
    # @param proto_method [Symbol] Method to check for self-converting conditions (:to_proto or :to_durable_proto)
    # @param proto_arg [Object, nil] Argument to pass to proto_method (action for :to_proto, key for :to_durable_proto)
    # @param parent_override_conditions [Array, nil] Accumulator for parent override condition protos;
    #   nil where parent conditions are not supported (durable waits)
    def convert_condition(cond, action:, sleep_conditions:, user_event_conditions:,
                          parent_override_conditions: nil,
                          or_group_id: nil, readable_data_key: nil,
                          proto_method: :to_proto, proto_arg: nil, config: nil)
      if cond.is_a?(Hatchet::OrCondition)
        # A nested or_ joins the group it sits in; the engine ANDs separate groups.
        group_id = or_group_id || SecureRandom.uuid
        cond.conditions.each do |inner|
          convert_condition(inner, action: action, sleep_conditions: sleep_conditions,
                                   user_event_conditions: user_event_conditions,
                                   parent_override_conditions: parent_override_conditions,
                                   or_group_id: group_id, readable_data_key: readable_data_key,
                                   proto_method: proto_method, proto_arg: proto_arg, config: config,)
        end
        return
      end

      or_group_id ||= SecureRandom.uuid

      if cond.is_a?(Hatchet::ParentCondition)
        msg = "ParentCondition is only supported in a task's wait_for or skip_if"
        raise ArgumentError, msg if parent_override_conditions.nil?

        convert_parent_condition(cond, action: action, or_group_id: or_group_id,
                                       parent_override_conditions: parent_override_conditions,)
      elsif cond.respond_to?(proto_method)
        # Condition object knows how to convert itself
        proto = cond.public_send(proto_method, proto_arg || action)
        case proto
        when ::V1::SleepMatchCondition
          sleep_conditions << proto
        when ::V1::UserEventMatchCondition
          user_event_conditions << proto
        end
      elsif cond.is_a?(Hatchet::SleepCondition)
        convert_sleep_condition(cond.duration, action: action, or_group_id: or_group_id,
                                               sleep_conditions: sleep_conditions,)
      elsif cond.is_a?(Hatchet::UserEventCondition)
        convert_user_event_condition(cond.event_key, action: action, or_group_id: or_group_id,
                                                     expression: cond.expression || "",
                                                     user_event_conditions: user_event_conditions,
                                                     config: config,)
      elsif cond.is_a?(Hash)
        convert_hash_condition(cond, action: action, or_group_id: or_group_id,
                                     readable_data_key: readable_data_key,
                                     sleep_conditions: sleep_conditions,
                                     user_event_conditions: user_event_conditions,
                                     config: config,)
      elsif cond.respond_to?(:event_key) && cond.event_key
        expression = cond.respond_to?(:expression) ? (cond.expression || "") : ""
        convert_user_event_condition(cond.event_key, action: action, or_group_id: or_group_id,
                                                     expression: expression,
                                                     user_event_conditions: user_event_conditions,
                                                     config: config,)
      elsif cond.respond_to?(:duration) && cond.duration
        convert_sleep_condition(cond.duration, action: action, or_group_id: or_group_id,
                                               sleep_conditions: sleep_conditions,)
      end
    end

    # @param cond [Hatchet::ParentCondition]
    def convert_parent_condition(cond, action:, or_group_id:, parent_override_conditions:)
      parent = cond.parent
      parent_name = parent.respond_to?(:name) ? parent.name.to_s : parent.to_s

      base_args = {
        readable_data_key: "#{parent_name}:#{cond.expression}",
        or_group_id: or_group_id,
        expression: cond.expression || "",
      }
      base_args[:action] = action if action

      parent_override_conditions << ::V1::ParentOverrideMatchCondition.new(
        base: ::V1::BaseMatchCondition.new(base_args),
        parent_readable_id: parent_name,
      )
    end

    # @param duration [Integer, String] Sleep duration (seconds as Integer, or Go duration string like "15s")
    def convert_sleep_condition(duration, action:, or_group_id:, sleep_conditions:)
      sleep_for = duration.is_a?(String) ? duration : "#{duration}s"

      base_args = {
        readable_data_key: "sleep:#{sleep_for}",
        or_group_id: or_group_id,
      }
      base_args[:action] = action if action

      base = ::V1::BaseMatchCondition.new(base_args)
      sleep_conditions << ::V1::SleepMatchCondition.new(
        base: base,
        sleep_for: sleep_for,
      )
    end

    # @param event_key [String] Event key
    # @param config [Hatchet::Config, nil] Config for namespace resolution
    def convert_user_event_condition(event_key, action:, or_group_id:, expression:, user_event_conditions:, config: nil)
      namespaced_key = config ? config.apply_namespace(event_key) : event_key

      base_args = {
        readable_data_key: namespaced_key,
        or_group_id: or_group_id,
        expression: expression,
      }
      base_args[:action] = action if action

      base = ::V1::BaseMatchCondition.new(base_args)
      user_event_conditions << ::V1::UserEventMatchCondition.new(
        base: base,
        user_event_key: namespaced_key,
      )
    end

    # @param cond [Hash] Hash-based condition
    # @param config [Hatchet::Config, nil] Config for namespace resolution
    def convert_hash_condition(cond, action:, or_group_id:, readable_data_key:,
                               sleep_conditions:, user_event_conditions:, config: nil)
      base_key = readable_data_key || cond[:readable_data_key] || cond[:key] || ""

      base_args = {
        readable_data_key: base_key,
        or_group_id: cond[:or_group_id] || or_group_id,
        expression: cond[:expression] || "",
      }
      base_args[:action] = action if action

      base = ::V1::BaseMatchCondition.new(base_args)

      if cond[:sleep_for]
        sleep_conditions << ::V1::SleepMatchCondition.new(
          base: base,
          sleep_for: cond[:sleep_for].to_s,
        )
      elsif cond[:event_key]
        namespaced_key = config ? config.apply_namespace(cond[:event_key]) : cond[:event_key]
        user_event_conditions << ::V1::UserEventMatchCondition.new(
          base: base,
          user_event_key: namespaced_key,
        )
      end
    end
  end
end
