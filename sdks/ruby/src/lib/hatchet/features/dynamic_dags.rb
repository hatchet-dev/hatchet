# frozen_string_literal: true

module Hatchet
  module Features
    # The dynamic DAGs client is a client for fetching dynamic DAGs created with
    # {Client#dynamic_dag}, or rebuilding them from saved JSON.
    #
    # @example Fetching a created dynamic DAG
    #   dag = hatchet.dynamic_dags.get(workflow_id, tasks: [greet, shout])
    #   dag.run({ "name" => "world" })
    class DynamicDags
      # @param client [Hatchet::Client] The client
      def initialize(client:)
        @client = client
      end

      # Fetch a created {DynamicDag} by its +workflow_id+, to run, schedule, or list runs of it.
      #
      # @param workflow_id [String] The +workflow_id+ of the created DAG
      # @param tasks [Array<Task>] The standalone tasks the DAG runs
      # @return [Hatchet::DynamicDag]
      # @raise [ArgumentError] If the DAG runs a task that is not in +tasks+
      def get(workflow_id, tasks:)
        DynamicDag.check_engine_supports_dynamic_dags(@client)
        DynamicDag.from_proto(@client.admin_grpc.get_dynamic_dag(workflow_id), tasks: tasks, client: @client)
      end

      # Rebuild a created {DynamicDag} from the output of its +to_json+, without calling Hatchet, to
      # run, schedule, or list runs of it.
      #
      # @param dag_json [String] The output of {DynamicDag#to_json}
      # @param tasks [Array<Task>] The standalone tasks the DAG runs
      # @return [Hatchet::DynamicDag]
      # @raise [ArgumentError] If the DAG runs a task that is not in +tasks+
      def from_json(dag_json, tasks:)
        DynamicDag.from_json(dag_json, tasks: tasks, client: @client)
      end
    end
  end
end
