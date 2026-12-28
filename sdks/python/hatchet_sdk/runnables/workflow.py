import asyncio
import json
from collections.abc import Callable, Sequence
from datetime import datetime, timedelta
from typing import (
    TYPE_CHECKING,
    Any,
    Concatenate,
    Generic,
    Literal,
    ParamSpec,
    TypeGuard,
    TypeVar,
    assert_never,
    cast,
    get_args,
    get_origin,
    get_type_hints,
    overload,
)

from pydantic import (
    BaseModel,
    ConfigDict,
    SkipValidation,
    TypeAdapter,
    ValidationError,
)

from hatchet_sdk.clients.listeners.run_event_listener import RunEventListener
from hatchet_sdk.clients.rest.models.v1_filter import V1Filter
from hatchet_sdk.clients.rest.models.workflow import Workflow as WorkflowModel
from hatchet_sdk.conditions import Condition, OrGroup
from hatchet_sdk.context.context import Context, DurableContext
from hatchet_sdk.contracts.v1.workflows_pb2 import (
    CreateWorkflowVersionRequest,
)
from hatchet_sdk.contracts.v1.workflows_pb2 import StickyStrategy as StickyStrategyProto
from hatchet_sdk.encryption import (
    decrypt_payload_if_encrypted,
    is_encrypted_payload,
    validate_payload,
)
from hatchet_sdk.exceptions import TaskRunError
from hatchet_sdk.runnables.contextvars import (
    ctx_durable_context,
)
from hatchet_sdk.runnables.eviction import (
    DEFAULT_DURABLE_TASK_EVICTION_POLICY,
    EvictionPolicy,
)
from hatchet_sdk.runnables.task import Task
from hatchet_sdk.runnables.types import (
    BatchMemberId,
    BatchTaskConfig,
    R,
    TaskDefaults,
    TaskPayloadForInternalUse,
    TaskType,
    TWorkflowInput,
    WorkflowConfig,
    normalize_validator,
)
from hatchet_sdk.serde import HATCHET_PYDANTIC_SENTINEL
from hatchet_sdk.types.concurrency import (
    ConcurrencyStrategy,
    normalize_concurrency_to_strategies,
)
from hatchet_sdk.types.labels import DesiredWorkerLabel
from hatchet_sdk.types.priority import Priority, priority_to_int
from hatchet_sdk.types.rate_limit import RateLimit
from hatchet_sdk.types.run_status import RunStatus
from hatchet_sdk.types.trigger import (
    ScheduleTriggerWorkflowOptions,
    TriggerWorkflowOptions,
    WorkflowRunTriggerConfig,
)
from hatchet_sdk.utils.aio import gather_max_concurrency
from hatchet_sdk.utils.proto_enums import convert_python_literal_to_proto
from hatchet_sdk.utils.typing import (
    CoroutineLike,
    JSONSerializableMapping,
    get_function_name,
)
from hatchet_sdk.workflow_run import WorkflowRunRef

if TYPE_CHECKING:
    from agents import FunctionTool
    from claude_agent_sdk import SdkMcpTool

    from hatchet_sdk import Hatchet
    from hatchet_sdk.features.cron import CronTrigger
    from hatchet_sdk.features.runs import TaskRunSummary
    from hatchet_sdk.features.scheduled import ScheduledRun


T = TypeVar("T")
P = ParamSpec("P")


MCPProvider = Literal["CLAUDE", "OPENAI"]


def _does_validator_accept_none(
    validator: TypeAdapter[TaskPayloadForInternalUse],
) -> bool:
    try:
        validator.validate_python(None)
    except ValidationError:
        return False

    return True


DEFAULT_SCHEDULE_TIMEOUT = timedelta(minutes=5)
DEFAULT_EXECUTION_TIMEOUT = timedelta(seconds=60)
DEFAULT_RETRIES = 0


class ComputedTaskParameters(BaseModel):
    model_config = ConfigDict(frozen=True)

    schedule_timeout: timedelta
    execution_timeout: timedelta
    retries: int
    backoff_factor: float | None
    backoff_max: timedelta | None


def _first_set(*candidates: T | None, otherwise: T) -> T:
    return next(
        (candidate for candidate in candidates if candidate is not None), otherwise
    )


def compute_task_parameters(
    *,
    schedule_timeout: timedelta | None,
    execution_timeout: timedelta | None,
    retries: int | None,
    backoff_factor: float | None,
    backoff_max: timedelta | None,
    task_defaults: TaskDefaults,
) -> ComputedTaskParameters:
    return ComputedTaskParameters(
        schedule_timeout=_first_set(
            schedule_timeout,
            task_defaults.schedule_timeout,
            otherwise=DEFAULT_SCHEDULE_TIMEOUT,
        ),
        execution_timeout=_first_set(
            execution_timeout,
            task_defaults.execution_timeout,
            otherwise=DEFAULT_EXECUTION_TIMEOUT,
        ),
        retries=_first_set(retries, task_defaults.retries, otherwise=DEFAULT_RETRIES),
        backoff_factor=_first_set(
            backoff_factor, task_defaults.backoff_factor, otherwise=None
        ),
        backoff_max=_first_set(backoff_max, task_defaults.backoff_max, otherwise=None),
    )


class TypedTriggerWorkflowRunConfig(BaseModel, Generic[TWorkflowInput]):
    model_config = ConfigDict(arbitrary_types_allowed=True)
    input: SkipValidation[TWorkflowInput]
    options: TriggerWorkflowOptions


class BaseWorkflow(Generic[TWorkflowInput]):
    def __init__(self, config: WorkflowConfig, client: "Hatchet") -> None:
        if config.encrypt_payloads and client.config.payload_encryptor is None:
            raise ValueError(
                f"`{config.name}` sets `encrypt_payloads=True`, but no `payload_encryptor` is set on the client config."
            )

        if config.encrypt_payloads and config.cron_input:
            raise ValueError(
                f"`{config.name}` sets `encrypt_payloads=True`, so it cannot set `cron_input`, which is registered with the workflow and "
                "would create a new workflow version every time a worker starts. Create the cron with `create_cron` and pass the input there."
            )

        self._config = config
        self._payload_encryptor = (
            client.config.payload_encryptor if config.encrypt_payloads else None
        )
        self._default_tasks: list[Task[TWorkflowInput, Any]] = []
        self._durable_tasks: list[Task[TWorkflowInput, Any]] = []
        self._on_failure_task: Task[TWorkflowInput, Any] | None = None
        self._on_success_task: Task[TWorkflowInput, Any] | None = None
        self._client = client
        self._cached_id: str | None = None

    @property
    def _service_name(self) -> str:
        return self._client.config.apply_namespace(self._config.name.lower())

    def _create_action_name(self, task: Task[TWorkflowInput, Any]) -> str:
        return self._service_name + ":" + task.name

    def _is_leaf_task(self, task: Task[TWorkflowInput, Any]) -> bool:
        return not any(task in t._parents for t in self.tasks if task != t)

    def _to_proto(self) -> CreateWorkflowVersionRequest:
        namespace = self._client.config.namespace
        service_name = self._service_name

        name = self.name
        event_triggers = [
            self._client.config.apply_namespace(event, namespace)
            for event in self._config.on_events
        ]

        if self._on_success_task:
            self._on_success_task._parents = [
                task
                for task in self.tasks
                if task._type == TaskType.DEFAULT and self._is_leaf_task(task)
            ]

        on_success_task = (
            t._to_proto(service_name) if (t := self._on_success_task) else None
        )

        tasks = [
            task._to_proto(service_name)
            for task in self.tasks
            if task._type == TaskType.DEFAULT
        ]

        if on_success_task:
            tasks += [on_success_task]

        on_failure_task = (
            t._to_proto(service_name) if (t := self._on_failure_task) else None
        )

        # the public signatures take Sequence, which admits tuples as well as lists
        if isinstance(self._config.concurrency, (list, tuple)):
            _concurrency_arr = [c.to_proto() for c in self._config.concurrency]
            _concurrency = None
        elif isinstance(self._config.concurrency, ConcurrencyStrategy):
            if self._config.concurrency.is_tenant_scoped:
                # concurrency_arr is the canonical field; the deprecated scalar field
                # predates tenant-scoped entries
                _concurrency_arr = [self._config.concurrency.to_proto()]
                _concurrency = None
            else:
                _concurrency_arr = []
                _concurrency = self._config.concurrency.to_proto()
        elif isinstance(self._config.concurrency, int):
            _concurrency_arr = []
            _concurrency = ConcurrencyStrategy.from_int(
                self._config.concurrency
            ).to_proto()
        else:
            _concurrency = None
            _concurrency_arr = []

        if self._config.input_validator is None:
            json_schema = None
        else:
            try:
                json_schema = json.dumps(
                    self._config.input_validator.json_schema()
                ).encode("utf-8")
            except Exception:
                json_schema = None

        return CreateWorkflowVersionRequest(
            name=name,
            description=self._config.description,
            version=self._config.version,
            event_triggers=event_triggers,
            cron_triggers=self._config.on_crons,
            tasks=tasks,
            cron_input=(
                self._serialize_input(self._config.cron_input, target="bytes")
                if self._config.cron_input
                else None
            ),
            on_failure_task=on_failure_task,
            sticky=convert_python_literal_to_proto(
                self._config.sticky, StickyStrategyProto
            ),
            concurrency=_concurrency,
            concurrency_arr=_concurrency_arr,
            default_priority=(
                priority_to_int(self._config.default_priority)
                if self._config.default_priority is not None
                else None
            ),
            default_filters=[f.to_proto() for f in self._config.default_filters],
            input_json_schema=json_schema,
            idempotency=(
                self._config.idempotency.to_proto()
                if self._config.idempotency
                else None
            ),
        )

    def _get_workflow_input(self, ctx: Context) -> TWorkflowInput:
        workflow_input: Any = ctx._workflow_input

        if self._payload_encryptor is not None:
            workflow_input = decrypt_payload_if_encrypted(
                workflow_input, self._payload_encryptor
            )
            ctx._output_key_name = self._payload_encryptor.get_key_name(workflow_input)

        if self._config.input_validator is None:
            return cast("TWorkflowInput", None)

        return cast(
            "TWorkflowInput",
            validate_payload(
                self._config.input_validator,
                decrypt_payload_if_encrypted(workflow_input, self._payload_encryptor),
                hide_input_values_in_errors=self._config.encrypt_payloads
                or is_encrypted_payload(ctx._workflow_input),
            ),
        )

    def _combine_additional_metadata(
        self, additional_metadata_from_trigger: JSONSerializableMapping
    ) -> JSONSerializableMapping:
        return {
            **self._config.default_additional_metadata,
            **additional_metadata_from_trigger,
        }

    def _create_trigger_run_options_with_combined_additional_meta(
        self,
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> TriggerWorkflowOptions:
        return TriggerWorkflowOptions(
            child_key=child_key,
            additional_metadata=self._combine_additional_metadata(
                additional_metadata or {}
            ),
            priority=priority,
            sticky=sticky,
            desired_worker_labels=desired_worker_labels,
        )

    def _create_schedule_options_with_combined_metadata(
        self,
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
    ) -> ScheduleTriggerWorkflowOptions:
        return ScheduleTriggerWorkflowOptions(
            child_key=child_key,
            additional_metadata=self._combine_additional_metadata(
                additional_metadata or {}
            ),
            priority=priority,
        )

    @property
    def input_validator(self) -> TypeAdapter[TWorkflowInput] | None:
        if self._config.input_validator is None:
            return None
        return cast("TypeAdapter[TWorkflowInput]", self._config.input_validator)

    @property
    def input_validator_type(self) -> type[TWorkflowInput] | None:
        if self._config.input_validator is None:
            return None
        return cast("type[TWorkflowInput]", self._config.input_validator._type)

    @property
    def tasks(self) -> list[Task[TWorkflowInput, Any]]:
        tasks = self._default_tasks + self._durable_tasks

        if self._on_failure_task:
            tasks += [self._on_failure_task]

        if self._on_success_task:
            tasks += [self._on_success_task]

        return tasks

    @property
    def name(self) -> str:
        """
        The (namespaced) name of the workflow.
        """
        return self._client.config.namespace + self._config.name

    def create_bulk_run_item(
        self,
        input: TWorkflowInput | None = None,
        *,
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> WorkflowRunTriggerConfig:
        """
        Create a bulk run item for the workflow. This is intended to be used in conjunction with the various `run_many` methods.

        :param input: The input data for the workflow.
        :param child_key: An optional key for deduplicating child workflow runs.
        :param additional_metadata: Additional metadata to attach to the workflow run.
        :param priority: The priority of the workflow run.
        :param sticky: Whether to run the workflow on the same worker as the task that triggers it.
        :param desired_worker_labels: A list of desired worker labels for worker affinity.

        :returns: A `WorkflowRunTriggerConfig` object that can be used to trigger the workflow run, which you then pass into the `run_many` methods.
        """
        return WorkflowRunTriggerConfig(
            workflow_name=self._config.name,
            input=self._serialize_input(input, target="bytes"),
            options=self._create_trigger_run_options_with_combined_additional_meta(
                child_key=child_key,
                additional_metadata=additional_metadata,
                priority=priority,
                sticky=sticky,
                desired_worker_labels=desired_worker_labels,
            ),
        )

    @overload
    def _serialize_input(
        self, input: TWorkflowInput | None, target: Literal["bytes"] = "bytes"
    ) -> str: ...

    @overload
    def _serialize_input(
        self, input: TWorkflowInput | None, target: Literal["dict"]
    ) -> JSONSerializableMapping: ...

    def _serialize_input(
        self,
        input: TWorkflowInput | None,
        target: Literal["bytes", "dict"] = "bytes",
    ) -> JSONSerializableMapping | str:
        if not input:
            return "{}" if target == "bytes" else {}

        if self._config.input_validator is None:
            raise TypeError(
                f"`{self.name}` has no `input_validator`, so it cannot be given an input. "
                "Declare one (e.g. `input_validator=dict[str, Any]`) to pass it an input."
            )

        if self._payload_encryptor is not None:
            encrypted_input = self._payload_encryptor.encrypt_input(
                self._config.input_validator.dump_json(
                    input,
                    context=HATCHET_PYDANTIC_SENTINEL,
                )
            )

            if target == "bytes":
                return json.dumps(encrypted_input)

            return encrypted_input

        if target == "bytes":
            return self._config.input_validator.dump_json(
                input,
                context=HATCHET_PYDANTIC_SENTINEL,
            ).decode("utf-8")

        return cast(
            "JSONSerializableMapping",
            self._config.input_validator.dump_python(
                input,
                mode="json",
                context=HATCHET_PYDANTIC_SENTINEL,
            ),
        )

    def get_id(self) -> str:
        """
        Get the ID of the workflow. The ID is fetched from the API on the first call and cached afterwards.

        :raises ValueError: If no workflow ID is found for the workflow name.
        :returns: The ID of the workflow.
        """
        if self._cached_id is not None:
            return self._cached_id

        matching_workflow = next(
            (
                workflow
                for workflow in self._client.workflows.list(workflow_name=self.name)
                if workflow.name == self.name
            ),
            None,
        )

        if matching_workflow is None:
            raise ValueError(f"No id found for {self.name}")

        self._cached_id = matching_workflow.metadata.id

        return self._cached_id

    async def aio_get_id(self) -> str:
        """
        Get the ID of the workflow. The ID is fetched from the API on the first call and cached afterwards.

        :returns: The ID of the workflow.
        """
        return await asyncio.to_thread(self.get_id)

    def list_runs(
        self,
        *,
        since: datetime | None = None,
        until: datetime | None = None,
        limit: int | None = None,
        offset: int | None = None,
        statuses: list[RunStatus] | None = None,
        additional_metadata: dict[str, str] | None = None,
        worker_id: str | None = None,
        parent_task_run_id: str | None = None,
        only_tasks: bool = False,
        triggering_event_id: str | None = None,
    ) -> "list[TaskRunSummary]":
        """
        List runs of the workflow.

        :param since: The start time for the runs to be listed.
        :param until: The end time for the runs to be listed.
        :param limit: The maximum number of runs to be listed. Returns every matching run if not set.
        :param offset: The offset for pagination.
        :param statuses: The statuses of the runs to be listed.
        :param additional_metadata: Additional metadata for filtering the runs.
        :param worker_id: The ID of the worker that ran the tasks.
        :param parent_task_run_id: The ID of the parent task run.
        :param only_tasks: Whether to list only task runs.
        :param triggering_event_id: The ID of the event that triggered the task run.

        :returns: The runs of the workflow, as `TaskRunSummary` objects.
        """
        return self._client.runs.list(
            workflow_ids=[self.get_id()],
            since=since,
            only_tasks=only_tasks,
            offset=offset,
            limit=limit,
            statuses=statuses,
            until=until,
            additional_metadata=additional_metadata,
            worker_id=worker_id,
            parent_task_run_id=parent_task_run_id,
            triggering_event_id=triggering_event_id,
        )

    async def aio_list_runs(
        self,
        *,
        since: datetime | None = None,
        until: datetime | None = None,
        limit: int | None = None,
        offset: int | None = None,
        statuses: list[RunStatus] | None = None,
        additional_metadata: dict[str, str] | None = None,
        worker_id: str | None = None,
        parent_task_run_id: str | None = None,
        only_tasks: bool = False,
        triggering_event_id: str | None = None,
    ) -> "list[TaskRunSummary]":
        """
        List runs of the workflow.

        :param since: The start time for the runs to be listed.
        :param until: The end time for the runs to be listed.
        :param limit: The maximum number of runs to be listed. Returns every matching run if not set.
        :param offset: The offset for pagination.
        :param statuses: The statuses of the runs to be listed.
        :param additional_metadata: Additional metadata for filtering the runs.
        :param worker_id: The ID of the worker that ran the tasks.
        :param parent_task_run_id: The ID of the parent task run.
        :param only_tasks: Whether to list only task runs.
        :param triggering_event_id: The ID of the event that triggered the task run.

        :returns: The runs of the workflow, as `TaskRunSummary` objects.
        """
        return await self._client.runs.aio_list(
            workflow_ids=[await self.aio_get_id()],
            since=since,
            only_tasks=only_tasks,
            offset=offset,
            limit=limit,
            statuses=statuses,
            until=until,
            additional_metadata=additional_metadata,
            worker_id=worker_id,
            parent_task_run_id=parent_task_run_id,
            triggering_event_id=triggering_event_id,
        )

    def create_filter(
        self,
        expression: str,
        scope: str,
        *,
        payload: JSONSerializableMapping | None = None,
    ) -> V1Filter:
        """
        Create a new filter.

        :param expression: The expression to evaluate for the filter.
        :param scope: The scope for the filter.
        :param payload: The payload to send with the filter.

        :return: The created filter.
        """
        return self._client.filters.create(
            workflow_id=self.get_id(),
            expression=expression,
            scope=scope,
            payload=payload,
        )

    async def aio_create_filter(
        self,
        expression: str,
        scope: str,
        *,
        payload: JSONSerializableMapping | None = None,
    ) -> V1Filter:
        """
        Create a new filter.

        :param expression: The expression to evaluate for the filter.
        :param scope: The scope for the filter.
        :param payload: The payload to send with the filter.

        :return: The created filter.
        """
        return await asyncio.to_thread(
            self.create_filter,
            expression=expression,
            scope=scope,
            payload=payload,
        )

    def schedule(
        self,
        trigger_at: datetime,
        input: TWorkflowInput | None = None,
        *,
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
    ) -> "ScheduledRun":
        """
        Schedule a workflow to run at a specific time.

        :param trigger_at: The time at which to schedule the workflow.
        :param input: The input data for the workflow.
        :param child_key: An optional key for deduplicating child workflow runs.
        :param additional_metadata: Additional metadata to attach to the workflow run.
        :param priority: The priority of the scheduled workflow run.

        :returns: The scheduled run.
        """
        options = self._create_schedule_options_with_combined_metadata(
            child_key=child_key,
            additional_metadata=additional_metadata,
            priority=priority,
        )

        workflow_version = self._client._admin_client.schedule_workflow(
            name=self._config.name,
            schedules=[trigger_at],
            input=self._serialize_input(input, target="bytes"),
            options=options,
        )

        return self._client.scheduled.get(workflow_version.scheduled_workflows[0].id)

    async def aio_schedule(
        self,
        trigger_at: datetime,
        input: TWorkflowInput | None = None,
        *,
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
    ) -> "ScheduledRun":
        """
        Schedule a workflow to run at a specific time.

        :param trigger_at: The time at which to schedule the workflow.
        :param input: The input data for the workflow.
        :param child_key: An optional key for deduplicating child workflow runs.
        :param additional_metadata: Additional metadata to attach to the workflow run.
        :param priority: The priority of the scheduled workflow run.

        :returns: The scheduled run.
        """
        return await asyncio.to_thread(
            self.schedule,
            trigger_at=trigger_at,
            input=input,
            child_key=child_key,
            additional_metadata=additional_metadata,
            priority=priority,
        )

    def create_cron(
        self,
        cron_name: str,
        expression: str,
        input: TWorkflowInput | None = None,
        *,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
    ) -> "CronTrigger":
        """
        Create a cron job for the workflow.

        :param cron_name: The name of the cron job.
        :param expression: The cron expression that defines the schedule for the cron job.
        :param input: The input data for the workflow.
        :param additional_metadata: Additional metadata for the cron job.
        :param priority: The priority of the cron job.

        :returns: The created cron trigger.
        """
        return self._client.crons.create(
            workflow_name=self._config.name,
            cron_name=cron_name,
            expression=expression,
            input=self._serialize_input(input, target="dict"),
            additional_metadata=additional_metadata or {},
            priority=priority,
        )

    async def aio_create_cron(
        self,
        cron_name: str,
        expression: str,
        input: TWorkflowInput | None = None,
        *,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
    ) -> "CronTrigger":
        """
        Create a cron job for the workflow.

        :param cron_name: The name of the cron job.
        :param expression: The cron expression that defines the schedule for the cron job.
        :param input: The input data for the workflow.
        :param additional_metadata: Additional metadata for the cron job.
        :param priority: The priority of the cron job.

        :returns: The created cron trigger.
        """
        return await asyncio.to_thread(
            self.create_cron,
            cron_name=cron_name,
            expression=expression,
            input=input,
            additional_metadata=additional_metadata,
            priority=priority,
        )

    def delete(self) -> None:
        """
        Permanently delete the workflow.

        **DANGEROUS: This will delete a workflow and all of its data**
        """
        self._client.workflows.delete(self.get_id())

    async def aio_delete(self) -> None:
        """
        Permanently delete the workflow.

        **DANGEROUS: This will delete a workflow and all of its data**
        """
        await self._client.workflows.aio_delete(await self.aio_get_id())

    def pause(
        self,
        queue_ttl: timedelta,
        *,
        paused_workflow_cron_run_queue_behavior: Literal["DROP", "QUEUE"] = "QUEUE",
        paused_workflow_scheduled_run_queue_behavior: Literal[
            "DROP", "QUEUE"
        ] = "QUEUE",
    ) -> WorkflowModel:
        """
        Pause the workflow.

        :param queue_ttl: The TTL for queued runs while the workflow is paused before they get dropped.
        :param paused_workflow_cron_run_queue_behavior: The behavior of cron runs triggered while the workflow is paused.
        :param paused_workflow_scheduled_run_queue_behavior: The behavior of scheduled runs triggered while the workflow is paused.
        :return: The updated workflow.
        """

        return self._client.workflows.pause(
            self.get_id(),
            queue_ttl,
            paused_workflow_cron_run_queue_behavior=paused_workflow_cron_run_queue_behavior,
            paused_workflow_scheduled_run_queue_behavior=paused_workflow_scheduled_run_queue_behavior,
        )

    async def aio_pause(
        self,
        queue_ttl: timedelta,
        *,
        paused_workflow_cron_run_queue_behavior: Literal["DROP", "QUEUE"] = "QUEUE",
        paused_workflow_scheduled_run_queue_behavior: Literal[
            "DROP", "QUEUE"
        ] = "QUEUE",
    ) -> WorkflowModel:
        """
        Pause the workflow.

        :param queue_ttl: The TTL for queued runs while the workflow is paused before they get dropped.
        :param paused_workflow_cron_run_queue_behavior: The behavior of cron runs triggered while the workflow is paused.
        :param paused_workflow_scheduled_run_queue_behavior: The behavior of scheduled runs triggered while the workflow is paused.
        :return: The updated workflow.
        """

        return await self._client.workflows.aio_pause(
            await self.aio_get_id(),
            queue_ttl,
            paused_workflow_cron_run_queue_behavior=paused_workflow_cron_run_queue_behavior,
            paused_workflow_scheduled_run_queue_behavior=paused_workflow_scheduled_run_queue_behavior,
        )

    def unpause(self) -> WorkflowModel:
        """
        Unpause the workflow.

        :return: The updated workflow.
        """

        return self._client.workflows.unpause(self.get_id())

    async def aio_unpause(self) -> WorkflowModel:
        """
        Unpause the workflow.

        :return: The updated workflow.
        """

        return await self._client.workflows.aio_unpause(await self.aio_get_id())

    @overload
    def mcp_tool(
        self,
        provider: Literal["CLAUDE"],
        **kwargs: Any,  # noqa: ANN401
    ) -> "SdkMcpTool[TWorkflowInput]": ...
    @overload
    def mcp_tool(
        self,
        provider: Literal["OPENAI"],
        **kwargs: Any,  # noqa: ANN401
    ) -> "FunctionTool": ...
    def mcp_tool(
        self,
        provider: MCPProvider,
        **kwargs: Any,
    ) -> "FunctionTool | SdkMcpTool[TWorkflowInput]":
        """
        Creates a wrapper around the workflow enabling its usage in MCP server implementations.
        Supports Claude and OpenAI agent SDKs, requires installing the `claude` or `openai` extra using (e.g.) `pip install hatchet-sdk[claude]`.

        :param provider: The Agent provider you are using the tool with.
        :param **kwargs: Additional arguments that will be passed to the underlying MCP Tool object constructor.


        :raises ValueError: if `provider` is not `"CLAUDE"` or `"OPENAI"`, or the runnable has no description or input validator.
        :raises NotImplementedError: If the runnable is neither a workflow nor a standalone task.

        :returns: The MCP tool configuration object.
        """
        accepted_providers = get_args(MCPProvider)
        if provider not in accepted_providers:
            raise ValueError(
                f"`provider` must be one of {list(accepted_providers)}. Got: {provider!r}"
            )

        if not self._config.description:
            raise ValueError(
                f"Runnable '{self._config.name}' has no description. "
                "Set description= when defining the workflow or task."
            )
        description = self._config.description
        if self.input_validator is None:
            raise ValueError(
                f"Runnable '{self._config.name}' has no input validator. "
                "Set input_validator= when defining the workflow or task."
            )
        input_schema = self.input_validator.json_schema()
        if isinstance(self, Workflow):
            match provider:
                case "CLAUDE":
                    from hatchet_sdk.runnables.mcp.claude import workflow_to_claude_mcp

                    return workflow_to_claude_mcp(
                        self, input_schema, description, **kwargs
                    )
                case "OPENAI":
                    from hatchet_sdk.runnables.mcp.openai import workflow_to_openai_mcp

                    return workflow_to_openai_mcp(
                        self, input_schema, description, **kwargs
                    )
                case _ as unreachable:
                    assert_never(unreachable)
        elif is_standalone(self):
            match provider:
                case "CLAUDE":
                    from hatchet_sdk.runnables.mcp.claude import task_to_claude_mcp

                    return task_to_claude_mcp(self, input_schema, description, **kwargs)
                case "OPENAI":
                    from hatchet_sdk.runnables.mcp.openai import task_to_openai_mcp

                    return task_to_openai_mcp(self, input_schema, description, **kwargs)
                case _ as unreachable:
                    assert_never(unreachable)
        else:
            raise NotImplementedError()


class Workflow(BaseWorkflow[TWorkflowInput]):
    """
    A Hatchet workflow, which allows you to define tasks to be run and perform actions on the workflow.

    Workflows in Hatchet represent coordinated units of work that can be triggered, scheduled, or run on a cron schedule.
    Each workflow can contain multiple tasks that can be arranged in dependencies (DAGs), have customized retry behavior,
    timeouts, concurrency controls, and more.

    Example:
    ```python
    from pydantic import BaseModel
    from hatchet_sdk import Hatchet

    class MyInput(BaseModel):
        name: str

    hatchet = Hatchet()
    workflow = hatchet.workflow(name="my-workflow", input_validator=MyInput)

    @workflow.task()
    def greet(input, ctx):
        return f"Hello, {input.name}!"

    # Run the workflow
    result = workflow.run(MyInput(name="World"))
    ```

    Workflows support various execution patterns including:
    - One-time execution with `run()` or `aio_run()`
    - Scheduled execution with `schedule()`
    - Cron-based recurring execution with `create_cron()`
    - Bulk operations with `run_many()`

    Tasks within workflows can be defined with `@workflow.task()` or `@workflow.durable_task()` decorators
    and can be arranged into complex dependency patterns.
    """

    @overload
    def run(
        self,
        input: TWorkflowInput = ...,
        *,
        wait_for_result: Literal[True] = True,
        return_workflow_run_id: Literal[False] = False,
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> dict[str, Any]: ...

    @overload
    def run(
        self,
        input: TWorkflowInput = ...,
        *,
        wait_for_result: Literal[True] = True,
        return_workflow_run_id: Literal[True],
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> tuple[dict[str, Any], str]: ...

    @overload
    def run(
        self,
        input: TWorkflowInput = ...,
        *,
        wait_for_result: Literal[False],
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> WorkflowRunRef: ...

    def run(
        self,
        input: TWorkflowInput = cast("TWorkflowInput", None),
        *,
        wait_for_result: bool = True,
        return_workflow_run_id: bool = False,
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> WorkflowRunRef | dict[str, Any] | tuple[dict[str, Any], str]:
        """
        Run the workflow synchronously and wait for it to complete.

        This method triggers a workflow run, blocks until completion, and returns the final result.

        :param input: The input data for the workflow, must match the workflow's input type.
        :param wait_for_result: If True, block until completion and return the result. If False, return a WorkflowRunRef immediately.
        :param return_workflow_run_id: If True, return a tuple of the result and the workflow run's ID. Can't be combined with `wait_for_result=False`, since the returned ref already has the ID.
        :param child_key: An optional key for deduplicating child workflow runs.
        :param additional_metadata: Additional metadata to attach to the workflow run.
        :param priority: The priority of the workflow run.
        :param sticky: Whether to run the workflow on the same worker as the task that triggers it.
        :param desired_worker_labels: A list of desired worker labels for worker affinity.

        :returns: The result of the workflow execution as a dictionary, a tuple of that result and the workflow run ID if return_workflow_run_id is True, or a WorkflowRunRef if wait_for_result is False.
        """

        ref = self._client._admin_client.run_workflow(
            workflow_name=self._config.name,
            input=self._serialize_input(input, target="bytes"),
            options=self._create_trigger_run_options_with_combined_additional_meta(
                child_key=child_key,
                additional_metadata=additional_metadata,
                priority=priority,
                sticky=sticky,
                desired_worker_labels=desired_worker_labels,
            ),
        )

        if not wait_for_result:
            return ref

        result = ref.result()

        return (result, ref.workflow_run_id) if return_workflow_run_id else result

    @overload
    async def aio_run(
        self,
        input: TWorkflowInput = ...,
        *,
        wait_for_result: Literal[True] = True,
        return_workflow_run_id: Literal[False] = False,
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> dict[str, Any]: ...

    @overload
    async def aio_run(
        self,
        input: TWorkflowInput = ...,
        *,
        wait_for_result: Literal[True] = True,
        return_workflow_run_id: Literal[True],
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> tuple[dict[str, Any], str]: ...

    @overload
    async def aio_run(
        self,
        input: TWorkflowInput = ...,
        *,
        wait_for_result: Literal[False],
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> WorkflowRunRef: ...

    async def aio_run(
        self,
        input: TWorkflowInput = cast("TWorkflowInput", None),
        *,
        wait_for_result: bool = True,
        return_workflow_run_id: bool = False,
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> WorkflowRunRef | dict[str, Any] | tuple[dict[str, Any], str]:
        """
        Run the workflow asynchronously and wait for it to complete.

        This method triggers a workflow run, awaits until completion, and returns the final result.

        :param input: The input data for the workflow, must match the workflow's input type.
        :param wait_for_result: If True, await completion and return the result. If False, return a WorkflowRunRef immediately.
        :param return_workflow_run_id: If True, return a tuple of the result and the workflow run's ID. Can't be combined with `wait_for_result=False`, since the returned ref already has the ID.
        :param child_key: An optional key for deduplicating child workflow runs.
        :param additional_metadata: Additional metadata to attach to the workflow run.
        :param priority: The priority of the workflow run.
        :param sticky: Whether to run the workflow on the same worker as the task that triggers it.
        :param desired_worker_labels: A list of desired worker labels for worker affinity.

        :returns: The result of the workflow execution as a dictionary, a tuple of that result and the workflow run ID if return_workflow_run_id is True, or a WorkflowRunRef if wait_for_result is False.

        :raises RuntimeError: If the workflow is triggered within a durable context that supports durable eviction but fails to spawn a durable child workflow.
        """

        options = self._create_trigger_run_options_with_combined_additional_meta(
            child_key=child_key,
            additional_metadata=additional_metadata,
            priority=priority,
            sticky=sticky,
            desired_worker_labels=desired_worker_labels,
        )

        durable_ctx = ctx_durable_context.get()
        if durable_ctx is not None:
            config = WorkflowRunTriggerConfig(
                workflow_name=self._config.name,
                input=self._serialize_input(input, target="bytes"),
                options=options,
            )
            durable_spawn_results = await durable_ctx._spawn_children_no_wait([config])
            if not durable_spawn_results:
                raise RuntimeError(
                    "Failed to spawn durable child workflow: no run references returned"
                )

            durable_spawn_result = durable_spawn_results[0]

            if not wait_for_result:
                return durable_ctx._ref_for_unawaited_child(
                    durable_spawn_result, task_names=[t.name for t in self.tasks]
                )

            result = await durable_ctx._aio_result_for_spawned_child(
                node_id=durable_spawn_result.node_id,
                branch_id=durable_spawn_result.branch_id,
                workflow_name=durable_spawn_result.workflow_name,
            )

            return (
                (result, durable_spawn_result.workflow_run_external_id)
                if return_workflow_run_id
                else result
            )

        ref = await self._client._admin_client.aio_run_workflow(
            workflow_name=self._config.name,
            input=self._serialize_input(input, target="bytes"),
            options=options,
        )

        if not wait_for_result:
            return ref

        result = await ref.aio_result()

        return (result, ref.workflow_run_id) if return_workflow_run_id else result

    def _get_result(
        self, ref: WorkflowRunRef, return_exceptions: bool
    ) -> dict[str, Any] | BaseException:
        try:
            return ref.result()
        except Exception as e:
            if return_exceptions:
                return e
            raise e

    @overload
    def run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        return_exceptions: Literal[True],
        wait_for_result: Literal[True] = True,
    ) -> list[dict[str, Any] | BaseException]: ...

    @overload
    def run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        return_exceptions: Literal[False] = False,
        wait_for_result: Literal[True] = True,
    ) -> list[dict[str, Any]]: ...

    @overload
    def run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        wait_for_result: Literal[False],
    ) -> list[WorkflowRunRef]: ...

    def run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        return_exceptions: bool = False,
        wait_for_result: bool = True,
    ) -> (
        list[dict[str, Any]]
        | list[dict[str, Any] | BaseException]
        | list[WorkflowRunRef]
    ):
        """
        Run a workflow in bulk.

        :param workflows: A list of `WorkflowRunTriggerConfig` objects, each representing a workflow run to be triggered.
        :param return_exceptions: If `True`, exceptions will be returned as part of the results instead of raising them.
        :param wait_for_result: If True, block until all runs complete and return results. If False, return a list of WorkflowRunRef immediately.
        :returns: A list of results for each workflow run, or a list of WorkflowRunRef if wait_for_result is False.
        """
        refs = self._client._admin_client.run_workflows(
            workflows=workflows,
        )

        if not wait_for_result:
            return refs

        return [self._get_result(ref, return_exceptions) for ref in refs]

    @overload
    async def aio_run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        return_exceptions: Literal[True],
        wait_for_result: Literal[True] = True,
    ) -> list[dict[str, Any] | BaseException]: ...

    @overload
    async def aio_run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        return_exceptions: Literal[False] = False,
        wait_for_result: Literal[True] = True,
    ) -> list[dict[str, Any]]: ...

    @overload
    async def aio_run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        wait_for_result: Literal[False],
    ) -> list[WorkflowRunRef]: ...

    async def aio_run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        return_exceptions: bool = False,
        wait_for_result: bool = True,
    ) -> (
        list[dict[str, Any]]
        | list[dict[str, Any] | BaseException]
        | list[WorkflowRunRef]
    ):
        """
        Run a workflow in bulk asynchronously.

        :param workflows: A list of `WorkflowRunTriggerConfig` objects, each representing a workflow run to be triggered.
        :param return_exceptions: If `True`, exceptions will be returned as part of the results instead of raising them.
        :param wait_for_result: If True, await completion and return results. If False, return a list of WorkflowRunRef immediately.
        :returns: A list of results for each workflow run, or a list of WorkflowRunRef if wait_for_result is False.
        """

        durable_ctx = ctx_durable_context.get()
        if durable_ctx is not None:
            durable_spawn_results = await durable_ctx._spawn_children_no_wait(workflows)

            if not wait_for_result:
                return [
                    durable_ctx._ref_for_unawaited_child(
                        durable_spawn_result,
                        ## `workflows` can include runs of other workflows
                        task_names=(
                            [t.name for t in self.tasks]
                            if durable_spawn_result.workflow_name == self._config.name
                            else []
                        ),
                    )
                    for durable_spawn_result in durable_spawn_results
                ]

            return await asyncio.gather(
                *[
                    durable_ctx._aio_result_for_spawned_child(
                        node_id=ref.node_id,
                        branch_id=ref.branch_id,
                        workflow_name=ref.workflow_name,
                    )
                    for ref in durable_spawn_results
                ],
                return_exceptions=return_exceptions,
            )

        refs = await self._client._admin_client.aio_run_workflows(
            workflows=workflows,
        )

        if not wait_for_result:
            return refs

        if return_exceptions:
            return await gather_max_concurrency(
                *[ref.aio_result() for ref in refs],
                return_exceptions=True,
                max_concurrency=10,
            )

        return await gather_max_concurrency(
            *[ref.aio_result() for ref in refs],
            return_exceptions=False,
            max_concurrency=10,
        )

    def _parse_task_name(
        self,
        name: str | None,
        func: Callable[..., Any],
    ) -> str:
        non_null_name = name or get_function_name(func)
        return non_null_name.lower()

    def task(
        self,
        name: str | None = None,
        *,
        schedule_timeout: timedelta | None = None,
        execution_timeout: timedelta | None = None,
        parents: list[Task[TWorkflowInput, Any]] | None = None,
        retries: int | None = None,
        rate_limits: list[RateLimit] | None = None,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
        backoff_factor: float | None = None,
        backoff_max: timedelta | None = None,
        concurrency: (
            int | ConcurrencyStrategy | Sequence[ConcurrencyStrategy] | None
        ) = None,
        wait_for: list[Condition | OrGroup] | None = None,
        skip_if: list[Condition | OrGroup] | None = None,
        cancel_if: list[Condition | OrGroup] | None = None,
        slot_cost: int | None = None,
        max_reassignments_allowed: int | None = None,
    ) -> Callable[
        [Callable[Concatenate[TWorkflowInput, Context, P], R | CoroutineLike[R]]],
        Task[TWorkflowInput, R],
    ]:
        """
        A decorator to transform a function into a Hatchet task that runs as part of a workflow.

        :param name: The name of the task. If not specified, defaults to the name of the function being wrapped by the `task` decorator.

        :param schedule_timeout: The maximum time to wait for the task to be scheduled. The run will be canceled if the task does not begin within this time.

        :param execution_timeout: The maximum time to wait for the task to complete. The run will be canceled if the task does not complete within this time.

        :param parents: A list of tasks that are parents of the task. Note: Parents must be defined before their children.

        :param retries: The number of times to retry the task before failing.

        :param rate_limits: A list of rate limit configurations for the task.

        :param desired_worker_labels: A list of desired worker labels that determine to which worker the task should be assigned. See documentation and examples on affinity and worker labels for more details.

        :param backoff_factor: The backoff factor for controlling exponential backoff in retries.

        :param backoff_max: The maximum delay between retries when using exponential backoff.

        :param concurrency: A list of concurrency expressions for the task. If an integer is provided, it is treated as a constant concurrency limit with a `GROUP_ROUND_ROBIN` strategy, which means that only `N` runs of the task may execute at any given time.

        :param wait_for: A list of conditions that must be met before the task can run.

        :param skip_if: A list of conditions that, if met, will cause the task to be skipped.

        :param cancel_if: A list of conditions that, if met, will cause the task to be canceled.

        :param slot_cost: The number of default worker slots this task consumes. A normal task consumes one. Set it higher for a task that needs more memory or CPU, so a worker runs fewer of them at once. A single worker must have that many free slots to run it.

        :param max_reassignments_allowed: The maximum number of times Hatchet will reassign the task to a new worker when the worker running it stops heartbeating or never acknowledges it. Once reached, the task fails instead of being reassigned. Set to `0` to never reassign the task, e.g. if re-running it would be unsafe. If not set, the server's default limit applies. The server's limit also caps this value.

        :returns: A decorator which creates a `Task` object.

        :raises ValueError: If `slot_cost` is not positive or `max_reassignments_allowed` is negative.
        """
        if slot_cost is not None and slot_cost <= 0:
            raise ValueError("slot_cost must be a positive integer")

        slot_requests = {"default": slot_cost} if slot_cost is not None else None

        computed_params = compute_task_parameters(
            schedule_timeout=schedule_timeout,
            execution_timeout=execution_timeout,
            retries=retries,
            backoff_factor=backoff_factor,
            backoff_max=backoff_max,
            task_defaults=self._config.task_defaults,
        )

        def inner(
            func: Callable[
                Concatenate[TWorkflowInput, Context, P], R | CoroutineLike[R]
            ],
        ) -> Task[TWorkflowInput, R]:
            labels = desired_worker_labels or []

            task = Task[TWorkflowInput, R](
                _fn=func,
                is_durable=False,
                workflow=self,
                type=TaskType.DEFAULT,
                name=self._parse_task_name(name, func),
                execution_timeout=computed_params.execution_timeout,
                schedule_timeout=computed_params.schedule_timeout,
                parents=parents,
                retries=computed_params.retries,
                rate_limits=[r.to_proto() for r in rate_limits or []],
                desired_worker_labels=labels,
                backoff_factor=computed_params.backoff_factor,
                backoff_max=computed_params.backoff_max,
                concurrency=normalize_concurrency_to_strategies(concurrency),
                wait_for=wait_for,
                skip_if=skip_if,
                cancel_if=cancel_if,
                slot_requests=slot_requests,
                max_reassignments_allowed=max_reassignments_allowed,
            )

            self._default_tasks.append(task)

            return task

        return inner

    @overload
    def batch_task(
        self,
        name: str | None = None,
        *,
        batch_max_size: int,
        batch_max_interval: timedelta | None = None,
        batch_group_key: str | None = None,
        batch_group_max_runs: int | None = None,
        broadcast_output: Literal[True],
        schedule_timeout: timedelta | None = None,
        execution_timeout: timedelta | None = None,
        parents: list[Task[TWorkflowInput, Any]] | None = None,
        rate_limits: list[RateLimit] | None = None,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
        backoff_factor: float | None = None,
        backoff_max: timedelta | None = None,
    ) -> Callable[
        [
            Callable[
                Concatenate[dict[BatchMemberId, TWorkflowInput], Context, P],
                R | CoroutineLike[R],
            ]
        ],
        Task[TWorkflowInput, R],
    ]: ...

    @overload
    def batch_task(
        self,
        name: str | None = None,
        *,
        batch_max_size: int,
        batch_max_interval: timedelta | None = None,
        batch_group_key: str | None = None,
        batch_group_max_runs: int | None = None,
        broadcast_output: Literal[False] = False,
        schedule_timeout: timedelta | None = None,
        execution_timeout: timedelta | None = None,
        parents: list[Task[TWorkflowInput, Any]] | None = None,
        rate_limits: list[RateLimit] | None = None,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
        backoff_factor: float | None = None,
        backoff_max: timedelta | None = None,
    ) -> Callable[
        [
            Callable[
                Concatenate[dict[BatchMemberId, TWorkflowInput], Context, P],
                dict[BatchMemberId, R] | CoroutineLike[dict[BatchMemberId, R]],
            ]
        ],
        Task[TWorkflowInput, R],
    ]: ...

    def batch_task(
        self,
        name: str | None = None,
        *,
        batch_max_size: int,
        batch_max_interval: timedelta | None = None,
        batch_group_key: str | None = None,
        batch_group_max_runs: int | None = None,
        broadcast_output: bool = False,
        schedule_timeout: timedelta | None = None,
        execution_timeout: timedelta | None = None,
        parents: list[Task[TWorkflowInput, Any]] | None = None,
        rate_limits: list[RateLimit] | None = None,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
        backoff_factor: float | None = None,
        backoff_max: timedelta | None = None,
    ) -> (
        Callable[
            [
                Callable[
                    Concatenate[dict[BatchMemberId, TWorkflowInput], Context, P],
                    R | CoroutineLike[R],
                ]
            ],
            Task[TWorkflowInput, R],
        ]
        | Callable[
            [
                Callable[
                    Concatenate[dict[BatchMemberId, TWorkflowInput], Context, P],
                    dict[BatchMemberId, R] | CoroutineLike[dict[BatchMemberId, R]],
                ]
            ],
            Task[TWorkflowInput, R],
        ]
    ):
        """
        .. note::
        **Preview:** This function is in beta and may change in future releases.

        A decorator to transform a function into a Hatchet *batch* task that runs as part of a workflow.

        Batch tasks buffer individual executions until Hatchet flushes the batch (size reached or flush interval),
        then invoke the handler once with all buffered inputs keyed by task run ID.

        The handler must return a dict mapping each task run ID to its output, or use `broadcast_output` to return the same result to all callsites.
        """

        if batch_max_size <= 0:
            raise ValueError("batch_max_size must be a positive integer")

        if batch_max_interval is not None and batch_max_interval.total_seconds() <= 0:
            raise ValueError("batch_max_interval must be positive when provided")

        if batch_group_max_runs is not None and batch_group_max_runs <= 0:
            raise ValueError(
                "batch_group_max_runs must be a positive integer when provided"
            )

        computed_params = compute_task_parameters(
            schedule_timeout=schedule_timeout,
            execution_timeout=execution_timeout,
            backoff_factor=backoff_factor,
            retries=None,
            backoff_max=backoff_max,
            task_defaults=self._config.task_defaults,
        )

        def inner(
            func: (
                Callable[
                    Concatenate[dict[BatchMemberId, TWorkflowInput], Context, P],
                    R | CoroutineLike[R],
                ]
                | Callable[
                    Concatenate[dict[BatchMemberId, TWorkflowInput], Context, P],
                    dict[BatchMemberId, R] | CoroutineLike[dict[BatchMemberId, R]],
                ]
            ),
        ) -> Task[TWorkflowInput, R]:
            labels = desired_worker_labels or []
            task = Task[TWorkflowInput, R](
                _fn=cast(
                    "Callable[[TWorkflowInput, Context], R | CoroutineLike[R]]", func
                ),
                is_durable=False,
                workflow=self,
                type=TaskType.DEFAULT,
                name=self._parse_task_name(name, func),
                execution_timeout=computed_params.execution_timeout,
                schedule_timeout=computed_params.schedule_timeout,
                parents=parents,
                retries=computed_params.retries,
                rate_limits=[r.to_proto() for r in rate_limits or []],
                desired_worker_labels=labels,
                backoff_factor=computed_params.backoff_factor,
                backoff_max=computed_params.backoff_max,
                concurrency=None,
                batch=BatchTaskConfig(
                    batch_max_size=batch_max_size,
                    batch_max_interval=batch_max_interval,
                    batch_group_key=batch_group_key,
                    batch_group_max_runs=batch_group_max_runs,
                    broadcast_output=broadcast_output,
                ),
                wait_for=None,
                skip_if=None,
                cancel_if=None,
            )

            self._default_tasks.append(task)

            return task

        return inner

    def durable_task(
        self,
        name: str | None = None,
        *,
        schedule_timeout: timedelta | None = None,
        execution_timeout: timedelta | None = None,
        parents: list[Task[TWorkflowInput, Any]] | None = None,
        retries: int | None = None,
        rate_limits: list[RateLimit] | None = None,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
        backoff_factor: float | None = None,
        backoff_max: timedelta | None = None,
        concurrency: (
            int | ConcurrencyStrategy | Sequence[ConcurrencyStrategy] | None
        ) = None,
        wait_for: list[Condition | OrGroup] | None = None,
        skip_if: list[Condition | OrGroup] | None = None,
        cancel_if: list[Condition | OrGroup] | None = None,
        eviction_policy: EvictionPolicy | None = DEFAULT_DURABLE_TASK_EVICTION_POLICY,
        max_reassignments_allowed: int | None = None,
        slot_cost: int | None = None,
    ) -> Callable[
        [
            Callable[
                Concatenate[TWorkflowInput, DurableContext, P], R | CoroutineLike[R]
            ]
        ],
        Task[TWorkflowInput, R],
    ]:
        """
        A decorator to transform a function into a durable Hatchet task that runs as part of a workflow.

        **IMPORTANT:** This decorator creates a _durable_ task, which works using Hatchet's durable execution capabilities. This is an advanced feature of Hatchet.

        See the Hatchet docs for more information on durable execution to decide if this is right for you.

        :param name: The name of the task. If not specified, defaults to the name of the function being wrapped by the `task` decorator.

        :param schedule_timeout: The maximum time to wait for the task to be scheduled. The run will be canceled if the task does not begin within this time.

        :param execution_timeout: The maximum time to wait for the task to complete. The run will be canceled if the task does not complete within this time.

        :param parents: A list of tasks that are parents of the task. Note: Parents must be defined before their children.

        :param retries: The number of times to retry the task before failing.

        :param rate_limits: A list of rate limit configurations for the task.

        :param desired_worker_labels: A list of desired worker labels that determine to which worker the task should be assigned. See documentation and examples on affinity and worker labels for more details.

        :param backoff_factor: The backoff factor for controlling exponential backoff in retries.

        :param backoff_max: The maximum delay between retries when using exponential backoff.

        :param concurrency: A list of concurrency expressions for the task. If an integer is provided, it is treated as a constant concurrency limit with a `GROUP_ROUND_ROBIN` strategy, which means that only `N` runs of the task may execute at any given time.

        :param wait_for: A list of conditions that must be met before the task can run.

        :param skip_if: A list of conditions that, if met, will cause the task to be skipped.

        :param cancel_if: A list of conditions that, if met, will cause the task to be canceled.

        :param eviction_policy: An optional eviction policy controlling when this durable task can be evicted from a worker slot while waiting.

        :param max_reassignments_allowed: The maximum number of times Hatchet will reassign the task to a new worker when the worker running it stops heartbeating or never acknowledges it. Once reached, the task fails instead of being reassigned. Set to `0` to never reassign the task, e.g. if re-running it would be unsafe. If not set, the server's default limit applies. The server's limit also caps this value.

        :param slot_cost: The number of durable worker slots this task consumes. A normal durable task consumes one. Set it higher for a task that needs more memory or CPU, so a worker runs fewer of them at once. A single worker must have that many free durable slots to run it.

        :returns: A decorator which creates a `Task` object.

        :raises ValueError: If `slot_cost` is not positive.
        """
        if slot_cost is not None and slot_cost <= 0:
            raise ValueError("slot_cost must be a positive integer")

        slot_requests = {"durable": slot_cost} if slot_cost is not None else None

        computed_params = compute_task_parameters(
            schedule_timeout=schedule_timeout,
            execution_timeout=execution_timeout,
            retries=retries,
            backoff_factor=backoff_factor,
            backoff_max=backoff_max,
            task_defaults=self._config.task_defaults,
        )

        def inner(
            func: Callable[
                Concatenate[TWorkflowInput, DurableContext, P], R | CoroutineLike[R]
            ],
        ) -> Task[TWorkflowInput, R]:
            labels = desired_worker_labels or []

            task = Task[TWorkflowInput, R](
                _fn=func,
                is_durable=True,
                workflow=self,
                type=TaskType.DEFAULT,
                name=self._parse_task_name(name, func),
                execution_timeout=computed_params.execution_timeout,
                schedule_timeout=computed_params.schedule_timeout,
                parents=parents,
                retries=computed_params.retries,
                rate_limits=[r.to_proto() for r in rate_limits or []],
                desired_worker_labels=labels,
                backoff_factor=computed_params.backoff_factor,
                backoff_max=computed_params.backoff_max,
                concurrency=normalize_concurrency_to_strategies(concurrency),
                wait_for=wait_for,
                skip_if=skip_if,
                cancel_if=cancel_if,
                eviction_policy=eviction_policy,
                max_reassignments_allowed=max_reassignments_allowed,
                slot_requests=slot_requests,
            )

            self._durable_tasks.append(task)

            return task

        return inner

    def on_failure_task(
        self,
        name: str | None = None,
        *,
        schedule_timeout: timedelta | None = None,
        execution_timeout: timedelta | None = None,
        retries: int | None = None,
        rate_limits: list[RateLimit] | None = None,
        backoff_factor: float | None = None,
        backoff_max: timedelta | None = None,
        concurrency: (
            int | ConcurrencyStrategy | Sequence[ConcurrencyStrategy] | None
        ) = None,
    ) -> Callable[
        [Callable[Concatenate[TWorkflowInput, Context, P], R | CoroutineLike[R]]],
        Task[TWorkflowInput, R],
    ]:
        """
        A decorator to transform a function into a Hatchet on-failure task that runs as the last task in a workflow that had at least one task fail.

        :param name: The name of the on-failure task. If not specified, defaults to the name of the function being wrapped by the `on_failure_task` decorator.

        :param schedule_timeout: The maximum time to wait for the task to be scheduled. The run will be canceled if the task does not begin within this time. Falls back to the workflow's `task_defaults`.

        :param execution_timeout: The maximum time to wait for the task to complete. The run will be canceled if the task does not complete within this time. Falls back to the workflow's `task_defaults`.

        :param retries: The number of times to retry the on-failure task before failing. Falls back to the workflow's `task_defaults`.

        :param rate_limits: A list of rate limit configurations for the on-failure task.

        :param backoff_factor: The backoff factor for controlling exponential backoff in retries.

        :param backoff_max: The maximum delay between retries when using exponential backoff.

        :param concurrency: A list of concurrency expressions for the on-failure task. If an integer is provided, it is treated as a constant concurrency limit with a `GROUP_ROUND_ROBIN` strategy, which means that only `N` runs of the task may execute at any given time.

        :returns: A decorator which creates a `Task` object.
        """

        computed_params = compute_task_parameters(
            schedule_timeout=schedule_timeout,
            execution_timeout=execution_timeout,
            retries=retries,
            backoff_factor=backoff_factor,
            backoff_max=backoff_max,
            task_defaults=self._config.task_defaults,
        )

        def inner(
            func: Callable[
                Concatenate[TWorkflowInput, Context, P], R | CoroutineLike[R]
            ],
        ) -> Task[TWorkflowInput, R]:
            task = Task[TWorkflowInput, R](
                is_durable=False,
                _fn=func,
                workflow=self,
                type=TaskType.ON_FAILURE,
                name=self._parse_task_name(name, func) + "-on-failure",
                execution_timeout=computed_params.execution_timeout,
                schedule_timeout=computed_params.schedule_timeout,
                retries=computed_params.retries,
                rate_limits=[r.to_proto() for r in rate_limits or []],
                backoff_factor=computed_params.backoff_factor,
                backoff_max=computed_params.backoff_max,
                concurrency=normalize_concurrency_to_strategies(concurrency),
                desired_worker_labels=None,
                parents=None,
                wait_for=None,
                skip_if=None,
                cancel_if=None,
            )

            if self._on_failure_task:
                raise ValueError("Only one on-failure task is allowed")

            self._on_failure_task = task

            return task

        return inner

    def on_success_task(
        self,
        name: str | None = None,
        *,
        schedule_timeout: timedelta | None = None,
        execution_timeout: timedelta | None = None,
        retries: int | None = None,
        rate_limits: list[RateLimit] | None = None,
        backoff_factor: float | None = None,
        backoff_max: timedelta | None = None,
        concurrency: (
            int | ConcurrencyStrategy | Sequence[ConcurrencyStrategy] | None
        ) = None,
    ) -> Callable[
        [Callable[Concatenate[TWorkflowInput, Context, P], R | CoroutineLike[R]]],
        Task[TWorkflowInput, R],
    ]:
        """
        A decorator to transform a function into a Hatchet on-success task that runs as the last task in a workflow that had all upstream tasks succeed.

        :param name: The name of the on-success task. If not specified, defaults to the name of the function being wrapped by the `on_success_task` decorator.

        :param schedule_timeout: The maximum time to wait for the task to be scheduled. The run will be canceled if the task does not begin within this time. Falls back to the workflow's `task_defaults`.

        :param execution_timeout: The maximum time to wait for the task to complete. The run will be canceled if the task does not complete within this time. Falls back to the workflow's `task_defaults`.

        :param retries: The number of times to retry the on-success task before failing. Falls back to the workflow's `task_defaults`.

        :param rate_limits: A list of rate limit configurations for the on-success task.

        :param backoff_factor: The backoff factor for controlling exponential backoff in retries.

        :param backoff_max: The maximum delay between retries when using exponential backoff.

        :param concurrency: A list of concurrency expressions for the on-success task. If an integer is provided, it is treated as a constant concurrency limit with a `GROUP_ROUND_ROBIN` strategy, which means that only `N` runs of the task may execute at any given time.

        :returns: A decorator which creates a Task object.
        """

        computed_params = compute_task_parameters(
            schedule_timeout=schedule_timeout,
            execution_timeout=execution_timeout,
            retries=retries,
            backoff_factor=backoff_factor,
            backoff_max=backoff_max,
            task_defaults=self._config.task_defaults,
        )

        def inner(
            func: Callable[
                Concatenate[TWorkflowInput, Context, P], R | CoroutineLike[R]
            ],
        ) -> Task[TWorkflowInput, R]:
            task = Task[TWorkflowInput, R](
                is_durable=False,
                _fn=func,
                workflow=self,
                type=TaskType.ON_SUCCESS,
                name=self._parse_task_name(name, func) + "-on-success",
                execution_timeout=computed_params.execution_timeout,
                schedule_timeout=computed_params.schedule_timeout,
                retries=computed_params.retries,
                rate_limits=[r.to_proto() for r in rate_limits or []],
                backoff_factor=computed_params.backoff_factor,
                backoff_max=computed_params.backoff_max,
                concurrency=normalize_concurrency_to_strategies(concurrency),
                parents=None,
                desired_worker_labels=None,
                wait_for=None,
                skip_if=None,
                cancel_if=None,
            )

            if self._on_success_task:
                raise ValueError("Only one on-success task is allowed")

            self._on_success_task = task

            return task

        return inner

    def add_task(self, task: "Standalone[TWorkflowInput, Any]") -> None:
        """
        Add a task to a workflow. Intended to be used with a previously existing task (a `Standalone`),
        such as one created with `@hatchet.task()`.

        For example:

        ```python
        @hatchet.task()
        def my_task(input, ctx) -> None:
            pass

        wf = hatchet.workflow(name="my-workflow")

        wf.add_task(my_task)
        ```
        """
        _task = task._task

        match _task._type:
            case TaskType.DEFAULT:
                self._default_tasks.append(_task)
            case TaskType.ON_FAILURE:
                if self._on_failure_task:
                    raise ValueError("Only one on-failure task is allowed")

                self._on_failure_task = _task
            case TaskType.ON_SUCCESS:
                if self._on_success_task:
                    raise ValueError("Only one on-success task is allowed")

                self._on_success_task = _task
            case _:
                raise ValueError("Invalid task type")


class TaskRunRef(Generic[TWorkflowInput, R]):
    def __init__(
        self,
        standalone: "Standalone[TWorkflowInput, R]",
        workflow_run_ref: WorkflowRunRef,
    ) -> None:
        self._s = standalone
        self._wrr = workflow_run_ref

        self.workflow_run_id = workflow_run_ref.workflow_run_id

    def __str__(self) -> str:
        return self.workflow_run_id

    async def aio_result(
        self,
        timeout: timedelta | None = None,  # noqa: ASYNC109
    ) -> R:
        result = await self._wrr.aio_result(timeout=timeout)

        return self._s._extract_result(result)

    def result(
        self,
        timeout: timedelta | None = None,
        *,
        poll_interval: timedelta | None = None,
    ) -> R:
        """
        Poll until the task run reaches a terminal state and return its output.

        :param timeout: The maximum time to wait for the run to complete. Waits indefinitely if not provided.
        :param poll_interval: The time between polls for the run's status. Defaults to the
            client ``sync_result_poll_interval`` (1 second). Values below 1 second are
            raised to 1 second.
        :returns: The extracted task output.
        """
        result = self._wrr.result(timeout=timeout, poll_interval=poll_interval)
        return self._s._extract_result(result)

    def _stream(self) -> RunEventListener:
        return self._wrr._stream()


class Standalone(BaseWorkflow[TWorkflowInput], Generic[TWorkflowInput, R]):
    def __init__(
        self, workflow: Workflow[TWorkflowInput], task: Task[TWorkflowInput, R]
    ) -> None:
        super().__init__(config=workflow._config, client=workflow._client)

        ## NOTE: This is a hack to assign the task back to the base workflow,
        ## since the decorator to mutate the tasks is not being called.
        self._default_tasks = [task]

        self._workflow = workflow
        self._task = task

        return_type = get_type_hints(self._task._fn).get("return")
        if self._task._batch and not self._task._batch.broadcast_output:
            origin = get_origin(return_type)
            args = get_args(return_type)
            if origin is dict and len(args) == 2:
                return_type = args[1]

        self._task_returns_none = return_type is type(None)
        self._output_validator: TypeAdapter[TaskPayloadForInternalUse] = TypeAdapter(
            normalize_validator(return_type)
        )

        is_return_type_unannotated = return_type is None
        self._payload_when_task_returned_nothing: dict[str, Any] | None = (
            None
            if is_return_type_unannotated
            or _does_validator_accept_none(self._output_validator)
            else {}
        )

    @overload
    def _extract_result(self, result: dict[str, Any]) -> R: ...

    @overload
    def _extract_result(self, result: BaseException) -> BaseException: ...

    def _extract_result(
        self, result: dict[str, Any] | BaseException
    ) -> R | BaseException:
        if isinstance(result, BaseException):
            return result

        if self._task_returns_none:
            return cast("R", None)

        # Durable child callbacks can return the task payload directly, while
        # non-durable child runs typically return {task_name: payload}.
        payload = result.get(self._task.name, result)

        # A task that returned `None` or `{}`, or that was cancelled, has no stored output.
        output = payload or self._payload_when_task_returned_nothing

        if output is None:
            return cast("R", None)

        return cast(
            "R",
            validate_payload(
                self._output_validator,
                output,
                hide_input_values_in_errors=self._config.encrypt_payloads,
            ),
        )

    @overload
    def run(
        self,
        input: TWorkflowInput = ...,
        *,
        wait_for_result: Literal[True] = True,
        return_workflow_run_id: Literal[False] = False,
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> R: ...

    @overload
    def run(
        self,
        input: TWorkflowInput = ...,
        *,
        wait_for_result: Literal[True] = True,
        return_workflow_run_id: Literal[True],
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> tuple[R, str]: ...

    @overload
    def run(
        self,
        input: TWorkflowInput = ...,
        *,
        wait_for_result: Literal[False],
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> TaskRunRef[TWorkflowInput, R]: ...

    def run(
        self,
        input: TWorkflowInput = cast("TWorkflowInput", None),
        *,
        wait_for_result: bool = True,
        return_workflow_run_id: bool = False,
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> TaskRunRef[TWorkflowInput, R] | R | tuple[R, str]:
        """
        Run the workflow synchronously and wait for it to complete.

        This method triggers a workflow run, blocks until completion, and returns the extracted result.

        :param input: The input data for the workflow.
        :param wait_for_result: If True, block until completion and return the result. If False, return a TaskRunRef immediately.
        :param return_workflow_run_id: If True, return a tuple of the result and the workflow run's ID. Can't be combined with `wait_for_result=False`, since the returned ref already has the ID.
        :param child_key: An optional key for deduplicating child workflow runs.
        :param additional_metadata: Additional metadata to attach to the workflow run.
        :param priority: The priority of the workflow run.
        :param sticky: Whether to run the workflow on the same worker as the task that triggers it.
        :param desired_worker_labels: A list of desired worker labels for worker affinity.

        :returns: The extracted result of the workflow execution, a tuple of that result and the workflow run ID if return_workflow_run_id is True, or a TaskRunRef if wait_for_result is False.
        """
        if not wait_for_result:
            ref = self._workflow.run(
                input,
                wait_for_result=False,
                child_key=child_key,
                additional_metadata=additional_metadata,
                priority=priority,
                sticky=sticky,
                desired_worker_labels=desired_worker_labels,
            )
            return TaskRunRef[TWorkflowInput, R](self, ref)

        raw_result, workflow_run_id = self._workflow.run(
            input,
            wait_for_result=True,
            return_workflow_run_id=True,
            child_key=child_key,
            additional_metadata=additional_metadata,
            priority=priority,
            sticky=sticky,
            desired_worker_labels=desired_worker_labels,
        )
        result = self._extract_result(raw_result)

        return (result, workflow_run_id) if return_workflow_run_id else result

    @overload
    async def aio_run(
        self,
        input: TWorkflowInput = ...,
        *,
        wait_for_result: Literal[True] = True,
        return_workflow_run_id: Literal[False] = False,
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> R: ...

    @overload
    async def aio_run(
        self,
        input: TWorkflowInput = ...,
        *,
        wait_for_result: Literal[True] = True,
        return_workflow_run_id: Literal[True],
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> tuple[R, str]: ...

    @overload
    async def aio_run(
        self,
        input: TWorkflowInput = ...,
        *,
        wait_for_result: Literal[False],
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> TaskRunRef[TWorkflowInput, R]: ...

    async def aio_run(
        self,
        input: TWorkflowInput = cast("TWorkflowInput", None),
        *,
        wait_for_result: bool = True,
        return_workflow_run_id: bool = False,
        child_key: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        priority: Priority | None = None,
        sticky: bool = False,
        desired_worker_labels: list[DesiredWorkerLabel] | None = None,
    ) -> TaskRunRef[TWorkflowInput, R] | R | tuple[R, str]:
        """
        Run the workflow asynchronously and wait for it to complete.

        This method triggers a workflow run, awaits until completion, and returns the extracted result.

        :param input: The input data for the workflow, must match the workflow's input type.
        :param wait_for_result: If True, await completion and return the result. If False, return a TaskRunRef immediately.
        :param return_workflow_run_id: If True, return a tuple of the result and the workflow run's ID. Can't be combined with `wait_for_result=False`, since the returned ref already has the ID.
        :param child_key: An optional key for deduplicating child workflow runs.
        :param additional_metadata: Additional metadata to attach to the workflow run.
        :param priority: The priority of the workflow run.
        :param sticky: Whether to run the workflow on the same worker as the task that triggers it.
        :param desired_worker_labels: A list of desired worker labels for worker affinity.

        :returns: The extracted result of the workflow execution, a tuple of that result and the workflow run ID if return_workflow_run_id is True, or a TaskRunRef if wait_for_result is False.
        """

        if not wait_for_result:
            ref = await self._workflow.aio_run(
                input,
                wait_for_result=False,
                child_key=child_key,
                additional_metadata=additional_metadata,
                priority=priority,
                sticky=sticky,
                desired_worker_labels=desired_worker_labels,
            )

            return TaskRunRef[TWorkflowInput, R](self, ref)

        raw_result, workflow_run_id = await self._workflow.aio_run(
            input,
            wait_for_result=True,
            return_workflow_run_id=True,
            child_key=child_key,
            additional_metadata=additional_metadata,
            priority=priority,
            sticky=sticky,
            desired_worker_labels=desired_worker_labels,
        )
        result = self._extract_result(raw_result)

        return (result, workflow_run_id) if return_workflow_run_id else result

    @overload
    def run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        return_exceptions: Literal[True],
        wait_for_result: Literal[True] = True,
    ) -> list[R | BaseException]: ...

    @overload
    def run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        return_exceptions: Literal[False] = False,
        wait_for_result: Literal[True] = True,
    ) -> list[R]: ...

    @overload
    def run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        wait_for_result: Literal[False],
    ) -> list[TaskRunRef[TWorkflowInput, R]]: ...

    def run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        return_exceptions: bool = False,
        wait_for_result: bool = True,
    ) -> list[R] | list[R | BaseException] | list[TaskRunRef[TWorkflowInput, R]]:
        """
        Run a workflow in bulk.

        :param workflows: A list of `WorkflowRunTriggerConfig` objects, each representing a workflow run to be triggered.
        :param return_exceptions: If `True`, exceptions will be returned as part of the results instead of raising them.
        :param wait_for_result: If True, block until all runs complete and return results. If False, return a list of TaskRunRef immediately.
        :returns: A list of results for each workflow run, or a list of TaskRunRef if wait_for_result is False.
        """
        if not wait_for_result:
            refs = self._workflow.run_many(workflows, wait_for_result=False)
            return [TaskRunRef[TWorkflowInput, R](self, ref) for ref in refs]

        return [
            self._extract_result(result)
            for result in self._workflow.run_many(
                workflows,
                ## hack: typing needs literal
                return_exceptions=True if return_exceptions else False,  # noqa: SIM210
                wait_for_result=True,
            )
        ]

    @overload
    async def aio_run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        return_exceptions: Literal[True],
        wait_for_result: Literal[True] = True,
    ) -> list[R | BaseException]: ...

    @overload
    async def aio_run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        return_exceptions: Literal[False] = False,
        wait_for_result: Literal[True] = True,
    ) -> list[R]: ...

    @overload
    async def aio_run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        wait_for_result: Literal[False],
    ) -> list[TaskRunRef[TWorkflowInput, R]]: ...

    async def aio_run_many(
        self,
        workflows: list[WorkflowRunTriggerConfig],
        *,
        return_exceptions: bool = False,
        wait_for_result: bool = True,
    ) -> list[R] | list[R | BaseException] | list[TaskRunRef[TWorkflowInput, R]]:
        """
        Run a workflow in bulk asynchronously.

        :param workflows: A list of `WorkflowRunTriggerConfig` objects, each representing a workflow run to be triggered.
        :param return_exceptions: If `True`, exceptions will be returned as part of the results instead of raising them.
        :param wait_for_result: If True, await completion and return results. If False, return a list of TaskRunRef immediately.
        :returns: A list of results for each workflow run, or a list of TaskRunRef if wait_for_result is False.
        """
        if not wait_for_result:
            refs = await self._workflow.aio_run_many(workflows, wait_for_result=False)
            return [TaskRunRef[TWorkflowInput, R](self, ref) for ref in refs]

        return [
            self._extract_result(result)
            for result in await self._workflow.aio_run_many(
                workflows,
                ## hack: typing needs literal
                return_exceptions=True if return_exceptions else False,  # noqa: SIM210
                wait_for_result=True,
            )
        ]

    def mock_run(
        self,
        input: TWorkflowInput | None = None,
        *,
        additional_metadata: JSONSerializableMapping | None = None,
        parent_outputs: dict[str, JSONSerializableMapping] | None = None,
        retry_count: int = 0,
        lifespan: Any = None,  # noqa: ANN401
        dependencies: dict[str, Any] | None = None,
        task_run_errors: dict[str, TaskRunError] | None = None,
        filter_payload: JSONSerializableMapping | None = None,
        workflow_run_id: str | None = None,
        task_run_id: str | None = None,
    ) -> R:
        """
        Mimic the execution of a task. This method is intended to be used to unit test
        tasks without needing to interact with the Hatchet engine. Use `mock_run` for sync
        tasks and `aio_mock_run` for async tasks.

        :param input: The input to the task.
        :param additional_metadata: Additional metadata to attach to the task.
        :param parent_outputs: Outputs from parent tasks, if any. This is useful for mimicking DAG functionality. For instance, if you have a task `task_2` that has a `parent` which is `task_1`, you can pass `parent_outputs={"task_1": {"result": "Hello, world!"}}` to `task_2.mock_run()` to be able to access `ctx.task_output(task_1)` in `task_2`.
        :param retry_count: The number of times the task has been retried.
        :param lifespan: The lifespan to be used in the task, which is useful if one was set on the worker. This will allow you to access `ctx.lifespan` inside of your task.
        :param dependencies: Dependencies to be injected into the task. This is useful for tasks that have dependencies defined using `Depends`. **IMPORTANT**: You must pass the dependencies _directly_, **not** the `Depends` objects themselves. For example, if you have a task that has a dependency `config: Annotated[str, Depends(get_config)]`, you should pass `dependencies={"config": "config_value"}` to `aio_mock_run`.
        :param task_run_errors: Errors from upstream tasks, keyed by task name. This is useful for testing on-failure tasks that read `ctx.task_run_errors` or `ctx.get_task_run_error`.
        :param filter_payload: The payload of the filter that matched the triggering event, which will be available as `ctx.filter_payload`.
        :param workflow_run_id: The id of the workflow run, which will be available as `ctx.workflow_run_id`. A random id is used if not provided.
        :param task_run_id: The id of the task run, which will be available as `ctx.task_run_id`. A random id is used if not provided.

        :return: The output of the task.
        """

        return self._task.mock_run(
            input=input,
            additional_metadata=additional_metadata,
            parent_outputs=parent_outputs,
            retry_count=retry_count,
            lifespan=lifespan,
            dependencies=dependencies,
            task_run_errors=task_run_errors,
            filter_payload=filter_payload,
            workflow_run_id=workflow_run_id,
            task_run_id=task_run_id,
        )

    async def aio_mock_run(
        self,
        input: TWorkflowInput | None = None,
        *,
        additional_metadata: JSONSerializableMapping | None = None,
        parent_outputs: dict[str, JSONSerializableMapping] | None = None,
        retry_count: int = 0,
        lifespan: Any = None,  # noqa: ANN401
        dependencies: dict[str, Any] | None = None,
        task_run_errors: dict[str, TaskRunError] | None = None,
        filter_payload: JSONSerializableMapping | None = None,
        workflow_run_id: str | None = None,
        task_run_id: str | None = None,
    ) -> R:
        """
        Mimic the execution of a task. This method is intended to be used to unit test
        tasks without needing to interact with the Hatchet engine. Use `mock_run` for sync
        tasks and `aio_mock_run` for async tasks.

        :param input: The input to the task.
        :param additional_metadata: Additional metadata to attach to the task.
        :param parent_outputs: Outputs from parent tasks, if any. This is useful for mimicking DAG functionality. For instance, if you have a task `task_2` that has a `parent` which is `task_1`, you can pass `parent_outputs={"task_1": {"result": "Hello, world!"}}` to `task_2.mock_run()` to be able to access `ctx.task_output(task_1)` in `task_2`.
        :param retry_count: The number of times the task has been retried.
        :param lifespan: The lifespan to be used in the task, which is useful if one was set on the worker. This will allow you to access `ctx.lifespan` inside of your task.
        :param dependencies: Dependencies to be injected into the task. This is useful for tasks that have dependencies defined using `Depends`. **IMPORTANT**: You must pass the dependencies _directly_, **not** the `Depends` objects themselves. For example, if you have a task that has a dependency `config: Annotated[str, Depends(get_config)]`, you should pass `dependencies={"config": "config_value"}` to `aio_mock_run`.
        :param task_run_errors: Errors from upstream tasks, keyed by task name. This is useful for testing on-failure tasks that read `ctx.task_run_errors` or `ctx.get_task_run_error`.
        :param filter_payload: The payload of the filter that matched the triggering event, which will be available as `ctx.filter_payload`.
        :param workflow_run_id: The id of the workflow run, which will be available as `ctx.workflow_run_id`. A random id is used if not provided.
        :param task_run_id: The id of the task run, which will be available as `ctx.task_run_id`. A random id is used if not provided.

        :return: The output of the task.
        """

        return await self._task.aio_mock_run(
            input=input,
            additional_metadata=additional_metadata,
            parent_outputs=parent_outputs,
            retry_count=retry_count,
            lifespan=lifespan,
            dependencies=dependencies,
            task_run_errors=task_run_errors,
            filter_payload=filter_payload,
            workflow_run_id=workflow_run_id,
            task_run_id=task_run_id,
        )

    @property
    def _is_async_function(self) -> bool:
        return self._task._is_async_function

    def get_run_ref(self, workflow_run_id: str) -> TaskRunRef[TWorkflowInput, R]:
        """
        Get a reference to a task run by its run ID.

        :param workflow_run_id: The ID of the run to get the reference for.
        :returns: A `TaskRunRef` object representing the reference to the task run.
        """
        wrr = self._workflow._client._runs_client.get_run_ref(workflow_run_id)
        return TaskRunRef[TWorkflowInput, R](self, wrr)

    async def aio_get_result(self, workflow_run_id: str) -> R:
        """
        Get the result of a task run by its run ID.

        :param workflow_run_id: The ID of the run to get the result for.
        :returns: The result of the task run.
        """
        run_ref = self.get_run_ref(workflow_run_id)

        return await run_ref.aio_result()

    def get_result(self, workflow_run_id: str) -> R:
        """
        Get the result of a task run by its run ID.

        :param workflow_run_id: The ID of the run to get the result for.
        :returns: The result of the task run.
        """
        run_ref = self.get_run_ref(workflow_run_id)

        return run_ref.result()

    @property
    def output_validator(self) -> TypeAdapter[R]:
        return cast("TypeAdapter[R]", self._output_validator)

    @property
    def output_validator_type(self) -> type[R]:
        return cast("type[R]", self._output_validator._type)


def is_standalone(
    workflow: BaseWorkflow[TWorkflowInput],
) -> TypeGuard[Standalone[TWorkflowInput, Any]]:
    return isinstance(workflow, Standalone)
