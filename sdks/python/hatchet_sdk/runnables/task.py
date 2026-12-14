import asyncio
from collections.abc import AsyncGenerator, Awaitable, Callable
from contextlib import (
    AbstractAsyncContextManager,
    AbstractContextManager,
    AsyncExitStack,
    asynccontextmanager,
)
from dataclasses import asdict, is_dataclass
from datetime import timedelta
from inspect import Parameter, iscoroutinefunction, signature
from types import TracebackType
from typing import (
    TYPE_CHECKING,
    Annotated,
    Any,
    Concatenate,
    Generic,
    ParamSpec,
    Protocol,
    TypeGuard,
    TypeVar,
    cast,
    get_args,
    get_origin,
    get_type_hints,
)
from uuid import uuid4

from pydantic import BaseModel, TypeAdapter
from typing_inspection.typing_objects import is_typealiastype

from hatchet_sdk.conditions import (
    Condition,
    OrGroup,
    ParentCondition,
    SleepCondition,
    UserEventCondition,
    _Action,
    flatten_conditions,
    raise_for_duplicate_readable_data_keys,
)
from hatchet_sdk.context.context import Context, DurableContext
from hatchet_sdk.contracts.v1.shared.condition_pb2 import TaskConditions
from hatchet_sdk.contracts.v1.workflows_pb2 import (
    CreateTaskOpts,
    CreateTaskRateLimit,
)
from hatchet_sdk.contracts.v1.workflows_pb2 import (
    TaskBatchConfig as TaskBatchConfigProto,
)
from hatchet_sdk.exceptions import InvalidDependencyError, TaskRunError
from hatchet_sdk.runnables.eviction import EvictionPolicy
from hatchet_sdk.runnables.types import (
    BatchMemberId,
    BatchTaskConfig,
    R,
    TaskIOValidator,
    TaskType,
    TWorkflowInput,
    TWorkflowInput_contra,
    normalize_validator,
)
from hatchet_sdk.serde import HATCHET_PYDANTIC_SENTINEL
from hatchet_sdk.types.concurrency import ConcurrencyStrategy
from hatchet_sdk.types.labels import DesiredWorkerLabel
from hatchet_sdk.types.priority import Priority, priority_to_int
from hatchet_sdk.utils.timedelta_to_expression import timedelta_to_expr
from hatchet_sdk.utils.typing import (
    AwaitableLike,
    CoroutineLike,
    JSONSerializableMapping,
    get_function_name,
)
from hatchet_sdk.worker.runner.utils.capture_logs import AsyncLogSender

if TYPE_CHECKING:
    from hatchet_sdk.runnables.workflow import Workflow

T = TypeVar("T")
T_co = TypeVar("T_co", covariant=True)
P = ParamSpec("P")


def is_async_context_manager(
    obj: Any,  # noqa: ANN401
) -> TypeGuard[AbstractAsyncContextManager[Any]]:
    """Type guard to check if an object is an async context manager."""
    return hasattr(obj, "__aenter__") and hasattr(obj, "__aexit__")


def is_sync_context_manager(
    obj: Any,  # noqa: ANN401
) -> TypeGuard[AbstractContextManager[Any]]:
    """Type guard to check if an object is a sync context manager."""
    return hasattr(obj, "__enter__") and hasattr(obj, "__exit__")


class DependencyFunc(Protocol[T_co, TWorkflowInput_contra]):
    def __call__(
        self,
        input: TWorkflowInput_contra,
        ctx: Context,
        *args: Any,  # noqa: ANN401
        **kwargs: Any,  # noqa: ANN401
    ) -> (
        T_co
        | CoroutineLike[T_co]
        | AbstractContextManager[T_co]
        | AbstractAsyncContextManager[T_co]
    ): ...

    __name__: str


class Depends(Generic[T, TWorkflowInput]):
    def __init__(
        self,
        fn: DependencyFunc[T, TWorkflowInput],
    ) -> None:
        sig = signature(fn)
        params = list(sig.parameters.values())

        if len(params) < 2:
            raise InvalidDependencyError(
                f"Dependency function {fn.__name__} must have at least two parameters: input and ctx. "
                f"Additional parameters can be dependencies."
            )

        self._fn = fn


def is_dependency(obj: object) -> TypeGuard[Depends[Any, Any]]:
    return isinstance(obj, Depends)


def find_dependency_in_annotation(param: Parameter) -> Depends[Any, Any] | None:
    annotation = param.annotation
    if is_typealiastype(annotation):
        annotation = annotation.__value__

    if get_origin(annotation) is not Annotated:
        return None

    return next(
        (item for item in get_args(annotation)[1:] if is_dependency(item)),
        None,
    )


## the exit callbacks return None so that a dependency can never suppress the task's exception,
## which would hide it from the dependencies exited after it and make a failed task look successful
async def enter_if_context_manager(
    value: Any,  # noqa: ANN401
    exit_stack: AsyncExitStack,
) -> Any:  # noqa: ANN401
    if is_async_context_manager(value):
        async_context_manager = value

        async def exit_without_suppressing(
            exc_type: type[BaseException] | None,
            exc: BaseException | None,
            traceback: TracebackType | None,
        ) -> None:
            await async_context_manager.__aexit__(exc_type, exc, traceback)

        entered_value = await async_context_manager.__aenter__()
        exit_stack.push_async_exit(exit_without_suppressing)
        return entered_value

    if is_sync_context_manager(value):
        sync_context_manager = value

        async def exit_in_thread_without_suppressing(
            exc_type: type[BaseException] | None,
            exc: BaseException | None,
            traceback: TracebackType | None,
        ) -> None:
            await asyncio.to_thread(
                sync_context_manager.__exit__, exc_type, exc, traceback
            )

        entered_value = await asyncio.to_thread(sync_context_manager.__enter__)
        exit_stack.push_async_exit(exit_in_thread_without_suppressing)
        return entered_value

    return value


class Task(Generic[TWorkflowInput, R]):
    def __init__(
        self,
        _fn: (
            Callable[Concatenate[TWorkflowInput, Context, P], R | CoroutineLike[R]]
            | Callable[Concatenate[TWorkflowInput, Context, P], AwaitableLike[R]]
            | Callable[
                Concatenate[dict[BatchMemberId, TWorkflowInput], Context, P],
                dict[BatchMemberId, R] | CoroutineLike[dict[BatchMemberId, R]],
            ]
            | (
                Callable[
                    Concatenate[TWorkflowInput, DurableContext, P], R | CoroutineLike[R]
                ]
                | Callable[
                    Concatenate[TWorkflowInput, DurableContext, P], AwaitableLike[R]
                ]
            )
        ),
        is_durable: bool,
        type: TaskType,
        workflow: "Workflow[TWorkflowInput]",
        name: str,
        execution_timeout: timedelta,
        schedule_timeout: timedelta,
        parents: "list[Task[TWorkflowInput, Any]] | None",
        retries: int,
        rate_limits: list[CreateTaskRateLimit] | None,
        desired_worker_labels: list[DesiredWorkerLabel] | None,
        backoff_factor: float | None,
        backoff_max: timedelta | None,
        concurrency: list[ConcurrencyStrategy] | None,
        wait_for: list[Condition | OrGroup] | None,
        skip_if: list[Condition | OrGroup] | None,
        cancel_if: list[Condition | OrGroup] | None,
        batch: BatchTaskConfig | None = None,
        slot_requests: dict[str, int] | None = None,
        eviction_policy: EvictionPolicy | None = None,
        max_reassignments_allowed: int | None = None,
        priority: Priority | None = None,
    ) -> None:
        self._is_durable = is_durable
        self._batch = batch
        self._eviction_policy = eviction_policy

        if slot_requests is None:
            slot_requests = {"durable": 1} if is_durable else {"default": 1}
        self._slot_requests = slot_requests

        self._fn = _fn
        self._is_async_function = iscoroutinefunction(self._fn)

        if is_durable and not self._is_async_function:
            raise TypeError("Durable tasks must be async functions.")

        self._workflow = workflow

        self._type = type
        self._execution_timeout = execution_timeout
        self._schedule_timeout = schedule_timeout
        self.name = name
        self._parents = parents or []
        self._retries = retries
        self._rate_limits = rate_limits or []
        self._desired_worker_labels: list[DesiredWorkerLabel] = (
            desired_worker_labels or []
        )
        self._backoff_factor = backoff_factor
        self._backoff_max = backoff_max
        self._concurrency = concurrency or []

        if max_reassignments_allowed is not None and max_reassignments_allowed < 0:
            raise ValueError("max_reassignments_allowed must be a non-negative integer")

        self._max_reassignments_allowed = max_reassignments_allowed
        self._priority: Priority | None = priority

        self._wait_for = flatten_conditions(wait_for or [])
        self._skip_if = flatten_conditions(skip_if or [])
        self._cancel_if = flatten_conditions(cancel_if or [])

        return_type = get_type_hints(_fn).get("return")

        # For batch tasks, the handler returns a dict of per-item outputs. We validate the item type,
        # unless broadcast_output is true
        if self._batch and not self._batch.broadcast_output:
            origin = get_origin(return_type)
            args = get_args(return_type)
            if origin is dict and len(args) == 2:
                return_type = args[1]

        self._validators: TaskIOValidator = TaskIOValidator(
            workflow_input=workflow._config.input_validator,
            task_output=TypeAdapter(normalize_validator(return_type)),
        )

        if not self._is_async_function and self._is_durable:
            raise TypeError("Durable tasks must be async functions.")

    async def _resolve_dependency(
        self,
        dependency: Depends[Any, Any],
        input: TWorkflowInput,
        ctx: Context | DurableContext,
        exit_stack: AsyncExitStack,
        resolved_values_by_dependency_fn: dict[Callable[..., Any], Any],
        resolution_stack: tuple[Callable[..., Any], ...],
    ) -> Any:  # noqa: ANN401
        fn = dependency._fn

        if fn in resolved_values_by_dependency_fn:
            return resolved_values_by_dependency_fn[fn]

        if fn in resolution_stack:
            stack_path = " -> ".join(get_function_name(f) for f in resolution_stack)
            raise InvalidDependencyError(
                f"Circular dependency detected: {fn.__name__} is already being resolved. "
                f"Dependency chain: {stack_path} -> {fn.__name__}"
            )

        sub_dependencies = await self._resolve_dependencies(
            fn,
            input,
            ctx,
            exit_stack,
            resolved_values_by_dependency_fn,
            (*resolution_stack, fn),
        )

        if iscoroutinefunction(fn):
            value = await fn(input, ctx, **sub_dependencies)
        else:
            value = await asyncio.to_thread(fn, input, ctx, **sub_dependencies)

        entered_value = await enter_if_context_manager(value, exit_stack)
        resolved_values_by_dependency_fn[fn] = entered_value

        return entered_value

    async def _resolve_dependencies(
        self,
        fn: Callable[..., Any],
        input: TWorkflowInput,
        ctx: Context | DurableContext,
        exit_stack: AsyncExitStack,
        resolved_values_by_dependency_fn: dict[Callable[..., Any], Any],
        resolution_stack: tuple[Callable[..., Any], ...],
    ) -> dict[str, Any]:
        dependencies: dict[str, Any] = {}

        for name, param in signature(fn).parameters.items():
            dependency = find_dependency_in_annotation(param)

            if dependency is not None:
                dependencies[name] = await self._resolve_dependency(
                    dependency,
                    input,
                    ctx,
                    exit_stack,
                    resolved_values_by_dependency_fn,
                    resolution_stack,
                )

        return dependencies

    @asynccontextmanager
    async def _unpack_dependencies_with_cleanup(
        self, ctx: Context | DurableContext
    ) -> AsyncGenerator[dict[str, Any], None]:
        input = self._workflow._get_workflow_input(ctx)

        async with AsyncExitStack() as exit_stack:
            yield await self._resolve_dependencies(
                self._fn, input, ctx, exit_stack, {}, ()
            )

    def _call(
        self, ctx: Context | DurableContext, dependencies: dict[str, Any] | None = None
    ) -> R:
        if self._is_async_function:
            raise TypeError(
                f"{self.name} is not a sync function. Use `_aio_call` instead."
            )

        workflow_input = self._workflow._get_workflow_input(ctx)
        dependencies = dependencies or {}

        if not iscoroutinefunction(self._fn):
            sync_fn = cast("Callable[..., R]", self._fn)
            return sync_fn(workflow_input, ctx, **dependencies)
        raise TypeError(f"{self.name} is not a sync function. Use `_aio_call` instead.")

    async def _aio_call(
        self, ctx: Context | DurableContext, dependencies: dict[str, Any] | None = None
    ) -> R:
        if not self._is_async_function:
            raise TypeError(
                f"{self.name} is not an async function. Use `_call` instead."
            )

        workflow_input = self._workflow._get_workflow_input(ctx)
        dependencies = dependencies or {}

        if iscoroutinefunction(self._fn):
            async_fn = cast("Callable[..., Awaitable[R]]", self._fn)
            return await async_fn(workflow_input, ctx, **dependencies)

        raise TypeError(f"{self.name} is not an async function. Use `_call` instead.")

    def _to_proto(self, service_name: str) -> CreateTaskOpts:
        labels = {d.key: d.to_proto() for d in self._desired_worker_labels}

        proto = CreateTaskOpts(
            readable_id=self.name,
            action=service_name + ":" + self.name,
            timeout=timedelta_to_expr(self._execution_timeout),
            inputs="{}",
            parents=[p.name for p in self._parents],
            retries=self._retries,
            rate_limits=self._rate_limits,
            worker_labels=labels,
            backoff_factor=self._backoff_factor,
            backoff_max_seconds=(
                int(self._backoff_max.total_seconds())
                if self._backoff_max is not None
                else None
            ),
            concurrency=[c.to_proto() for c in self._concurrency],
            conditions=self._conditions_to_proto(),
            schedule_timeout=timedelta_to_expr(self._schedule_timeout),
            is_durable=self._is_durable,
            slot_requests=self._slot_requests,
            max_reassignments_allowed=self._max_reassignments_allowed,
            priority=(
                priority_to_int(self._priority) if self._priority is not None else None
            ),
        )

        if self._batch is not None:
            batch_proto = TaskBatchConfigProto(
                batch_max_size=self._batch.batch_max_size
            )

            if self._batch.batch_max_interval is not None:
                interval_ms = int(self._batch.batch_max_interval.total_seconds() * 1000)
                if interval_ms <= 0:
                    raise ValueError(
                        "batch_max_interval must be positive when provided"
                    )
                batch_proto.batch_max_interval_ms = interval_ms

            if self._batch.batch_group_key is not None:
                batch_proto.batch_group_key = self._batch.batch_group_key

            if self._batch.batch_group_max_runs is not None:
                batch_proto.batch_group_max_runs = self._batch.batch_group_max_runs

            if self._batch.broadcast_output:
                batch_proto.broadcast_output = True

            proto.batch.CopyFrom(batch_proto)

        return proto

    def _assign_action(self, condition: Condition, action: _Action) -> Condition:
        condition._base.action = action

        return condition

    def _conditions_to_proto(self) -> TaskConditions:
        wait_for_conditions = [
            self._assign_action(w, _Action.QUEUE) for w in self._wait_for
        ]

        cancel_if_conditions = [
            self._assign_action(c, _Action.CANCEL) for c in self._cancel_if
        ]
        skip_if_conditions = [
            self._assign_action(s, _Action.SKIP) for s in self._skip_if
        ]

        conditions = wait_for_conditions + cancel_if_conditions + skip_if_conditions

        raise_for_duplicate_readable_data_keys(conditions)

        user_events = [
            c._to_proto(self._workflow._client.config)
            for c in conditions
            if isinstance(c, UserEventCondition)
        ]
        parent_overrides = [
            c._to_proto(self._workflow._client.config)
            for c in conditions
            if isinstance(c, ParentCondition)
        ]
        sleep_conditions = [
            c._to_proto(self._workflow._client.config)
            for c in conditions
            if isinstance(c, SleepCondition)
        ]

        return TaskConditions(
            parent_override_conditions=parent_overrides,
            sleep_conditions=sleep_conditions,
            user_event_conditions=user_events,
        )

    def _create_mock_context(
        self,
        input: TWorkflowInput | None,
        additional_metadata: JSONSerializableMapping | None = None,
        parent_outputs: dict[str, JSONSerializableMapping] | None = None,
        retry_count: int = 0,
        lifespan_context: Any = None,  # noqa: ANN401
        task_run_errors: dict[str, TaskRunError] | None = None,
        filter_payload: JSONSerializableMapping | None = None,
        workflow_run_id: str | None = None,
        task_run_id: str | None = None,
    ) -> Context | DurableContext:
        from hatchet_sdk.runnables.action import Action, ActionPayload, ActionType

        additional_metadata = additional_metadata or {}
        parent_outputs = parent_outputs or {}
        serialized_input: dict[str, Any] = {}

        if is_dataclass(input):
            serialized_input = asdict(input)
        elif isinstance(input, BaseModel):
            serialized_input = input.model_dump(context=HATCHET_PYDANTIC_SENTINEL)
        elif isinstance(input, dict):
            serialized_input = input

        action_payload = ActionPayload(
            input=serialized_input,
            parents=parent_outputs,
            task_run_errors={
                task_name: error._serialize(include_metadata=True)
                for task_name, error in (task_run_errors or {}).items()
            },
            triggers={"filter_payload": filter_payload or {}},
        )

        action = Action(
            tenant_id=self._workflow._client.config.tenant_id,
            worker_id=str(uuid4()),
            workflow_run_id=workflow_run_id or str(uuid4()),
            job_id=str(uuid4()),
            job_name="mock-job-name",
            job_run_id=str(uuid4()),
            task_id=str(uuid4()),
            task_run_external_id=task_run_id or str(uuid4()),
            action_id="mock:action",
            action_payload=action_payload,
            action_type=ActionType.START_STEP_RUN,
            retry_count=retry_count,
            additional_metadata=additional_metadata,
            child_workflow_index=None,
            child_workflow_key=None,
            parent_workflow_run_id=None,
            priority=priority_to_int(
                self._priority or self._workflow._config.default_priority or "LOW"
            ),
            workflow_version_id=str(uuid4()),
            workflow_id=str(uuid4()),
        )

        constructor = DurableContext if self._is_durable else Context

        return constructor(
            action=action,
            dispatcher_client=self._workflow._client._dispatcher_client,
            admin_client=self._workflow._client._admin_client,
            event_client=self._workflow._client._event_client,
            durable_event_listener=None,
            runs_client=self._workflow._client._runs_client,
            lifespan_context=lifespan_context,
            log_sender=AsyncLogSender(self._workflow._client._event_client),
            max_attempts=self._retries + 1,
            task_name=self.name,
            workflow_name=self._workflow.name,
            worker_labels=[],
        )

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
        :raises TypeError: If the task is an async function and `mock_run` is called, or if the task is a sync function and `aio_mock_run` is called.
        """

        if self._is_async_function:
            raise TypeError(
                f"{self.name} is not a sync function. Use `aio_mock_run` instead."
            )

        ctx = self._create_mock_context(
            input=input,
            additional_metadata=additional_metadata,
            parent_outputs=parent_outputs,
            retry_count=retry_count,
            lifespan_context=lifespan,
            task_run_errors=task_run_errors,
            filter_payload=filter_payload,
            workflow_run_id=workflow_run_id,
            task_run_id=task_run_id,
        )

        return self._call(ctx, dependencies)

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
        :raises TypeError: If the task is an async function and `mock_run` is called, or if the task is a sync function and `aio_mock_run` is called.
        """

        if not self._is_async_function:
            raise TypeError(
                f"{self.name} is not an async function. Use `mock_run` instead."
            )

        ctx = self._create_mock_context(
            input=input,
            additional_metadata=additional_metadata,
            parent_outputs=parent_outputs,
            retry_count=retry_count,
            lifespan_context=lifespan,
            task_run_errors=task_run_errors,
            filter_payload=filter_payload,
            workflow_run_id=workflow_run_id,
            task_run_id=task_run_id,
        )

        return await self._aio_call(ctx, dependencies)

    @property
    def output_validator(self) -> TypeAdapter[R]:
        return cast("TypeAdapter[R]", self._validators.task_output)

    @property
    def output_validator_type(self) -> type[R]:
        return cast("type[R]", self._validators.task_output._type)
