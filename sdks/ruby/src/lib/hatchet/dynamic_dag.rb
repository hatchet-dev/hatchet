# frozen_string_literal: true

module Hatchet
  # A standalone task in a dynamic DAG, with the standalone tasks it runs after and its conditions.
  #
  # @example
  #   Hatchet::DynamicDagTask.new(shout, parents: [greet])
  class DynamicDagTask
    # @return [Task] The standalone task to run
    attr_reader :task

    # @return [Array<Task>] The standalone tasks in the same DAG that must finish before this one runs
    attr_reader :parents

    # @return [Array] Conditions that must be met before the task runs
    attr_reader :wait_for

    # @return [Array] Conditions that skip the task
    attr_reader :skip_if

    # @return [Array] Conditions that cancel the task
    attr_reader :cancel_if

    # @param task [Task] The standalone task to run
    # @param parents [Array<Task>] The standalone tasks in the same DAG that must finish before this one runs
    # @param wait_for [Array] Conditions that must be met before the task runs
    # @param skip_if [Array] Conditions that skip the task
    # @param cancel_if [Array] Conditions that cancel the task
    def initialize(task, parents: [], wait_for: [], skip_if: [], cancel_if: [])
      @task = task
      @parents = parents
      @wait_for = wait_for
      @skip_if = skip_if
      @cancel_if = cancel_if
    end
  end

  # A DAG of standalone tasks that are already registered, built at runtime. Create it once with
  # {#create}, save {#to_json}, and rebuild it later with {Client#dynamic_dag_from_json} to run,
  # schedule, or list runs of it like any other workflow. Every run's input is passed to each task.
  #
  # Create these with {Client#dynamic_dag} or {Client#dynamic_dag_from_json}.
  class DynamicDag < Workflow
    # @param request [V1::CreateWorkflowVersionRequest] The DAG's registration request
    # @param tasks [Array<Task>] The standalone tasks the DAG runs
    # @param client [Hatchet::Client] The client
    def initialize(request:, tasks:, client:)
      raise ArgumentError, "a dynamic dag must have at least one task" if tasks.empty?

      super(name: request.name.delete_prefix(client.config.namespace), client: client)

      @request = request
      @standalone_tasks = tasks
    end

    # @param name [String] The name of the DAG
    # @param tasks [Array<DynamicDagTask>] The standalone tasks in the DAG, with their parents and conditions
    # @param client [Hatchet::Client] The client
    # @return [DynamicDag]
    def self.from_tasks(name:, tasks:, client:)
      task_names = tasks.map { |t| t.task.name }
      raise ArgumentError, "a task can only appear once in a dynamic dag" if task_names.uniq.length != task_names.length

      config = client.config
      request = ::V1::CreateWorkflowVersionRequest.new(
        name: config.apply_namespace(name),
        tasks: tasks.map do |t|
          conditions = ConditionConverter.build_task_conditions_proto(
            wait_for: t.wait_for, skip_if: t.skip_if, cancel_if: t.cancel_if, config: config,
          )

          ::V1::CreateTaskOpts.new(
            readable_id: t.task.name.to_s,
            action: action_name_of_standalone_task(t.task, config),
            parents: t.parents.map { |parent| parent.name.to_s },
            conditions: conditions,
          )
        end,
      )

      new(request: request, tasks: tasks.map(&:task), client: client)
    end

    # @param dag_json [String] The output of {#to_json}
    # @param tasks [Array<Task>] The standalone tasks the DAG runs
    # @param client [Hatchet::Client] The client
    # @return [DynamicDag]
    def self.from_json(dag_json, tasks:, client:)
      from_request(::V1::CreateWorkflowVersionRequest.decode_json(dag_json), tasks: tasks, client: client)
    end

    # @param request [V1::CreateWorkflowVersionRequest] The DAG's registration request
    # @param tasks [Array<Task>] The standalone tasks the DAG runs
    # @param client [Hatchet::Client] The client
    # @return [DynamicDag]
    # @raise [ArgumentError] If the DAG runs a task that is not in +tasks+
    def self.from_request(request, tasks:, client:)
      task_by_action_name = tasks.to_h { |t| [action_name_of_standalone_task(t, client.config), t] }

      dag_tasks = request.tasks.map do |task_proto|
        task_by_action_name.fetch(task_proto.action) do
          raise ArgumentError,
                "the dynamic dag runs task #{task_proto.readable_id.inspect} (action #{task_proto.action.inspect}), " \
                "which is not in `tasks`"
        end
      end

      new(request: request, tasks: dag_tasks, client: client)
    end

    # The action name a standalone task registers with on the worker; see {Workflow#to_proto}.
    #
    # @param task [Task] A standalone task
    # @param config [Hatchet::Config] The Hatchet configuration
    # @return [String]
    def self.action_name_of_standalone_task(task, config)
      "#{config.apply_namespace(task.workflow.name.downcase)}:#{task.name}"
    end

    # @param _config [Hatchet::Config] Unused; the stored request is already namespaced
    # @return [V1::CreateWorkflowVersionRequest]
    def to_proto(_config)
      @request
    end

    # Register this DAG with Hatchet so it can be run, unless a dynamic DAG with its name already
    # exists. Every task must already be registered by a worker.
    #
    # @return [DynamicDag] The DAG Hatchet has stored under this name, which is this one unless it already existed
    def create
      response = client.admin_grpc.create_dynamic_dag(@request)

      DynamicDag.from_request(response.dag, tasks: @standalone_tasks, client: client)
    end

    # Serialize this DAG so it can be saved and rebuilt later with {Client#dynamic_dag_from_json}.
    #
    # @return [String]
    def to_json(*)
      ::V1::CreateWorkflowVersionRequest.encode_json(@request)
    end

    # Get one task's output from the result of a run of this DAG.
    #
    # @param result [Hash] The result of a run of this DAG, as returned by {#run}
    # @param task [Task] The standalone task whose output to get
    # @return [Hash, Object] The task's output
    # @raise [ArgumentError] If the task is not in this DAG
    def get_task_output(result, task)
      raise ArgumentError, "#{task.name} is not in this dynamic dag" unless @standalone_tasks.include?(task)

      result[task.name.to_s]
    end
  end
end
