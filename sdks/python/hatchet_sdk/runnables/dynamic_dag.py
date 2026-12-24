import asyncio
import json
from collections.abc import Sequence
from typing import TYPE_CHECKING, Any, Generic

from google.protobuf import json_format

from hatchet_sdk.conditions import (
    Condition,
    OrGroup,
    build_task_conditions_proto,
    flatten_conditions,
)
from hatchet_sdk.contracts.v1.workflows_pb2 import (
    CreateTaskOpts,
    CreateWorkflowVersionRequest,
)
from hatchet_sdk.contracts.v1.workflows_pb2 import (
    DynamicDag as DynamicDagProto,
)
from hatchet_sdk.engine_version import MinEngineVersion, semver_less_than
from hatchet_sdk.runnables.types import R, TWorkflowInput, WorkflowConfig
from hatchet_sdk.runnables.workflow import Standalone, Workflow

if TYPE_CHECKING:
    from hatchet_sdk import Hatchet


def _check_engine_supports_dynamic_dags(client: "Hatchet") -> None:
    version = client._get_engine_version()

    if not version or semver_less_than(version, MinEngineVersion.DYNAMIC_DAG):
        raise RuntimeError(
            f"Dynamic DAGs require engine >= {MinEngineVersion.DYNAMIC_DAG.value} "
            f"(connected: {version or 'unknown'}). Please upgrade your Hatchet engine."
        )


async def _aio_check_engine_supports_dynamic_dags(client: "Hatchet") -> None:
    version = await client._aio_get_engine_version()

    if not version or semver_less_than(version, MinEngineVersion.DYNAMIC_DAG):
        raise RuntimeError(
            f"Dynamic DAGs require engine >= {MinEngineVersion.DYNAMIC_DAG.value} "
            f"(connected: {version or 'unknown'}). Please upgrade your Hatchet engine."
        )


class DynamicDagTask(Generic[TWorkflowInput]):
    """
    A standalone task in a dynamic DAG, with the standalone tasks it runs after and its conditions.

    :param task: The standalone task to run.
    :param parents: The standalone tasks in the same DAG that must finish before this one runs.
    :param wait_for: Conditions that must be met before the task runs.
    :param skip_if: Conditions that skip the task.
    :param cancel_if: Conditions that cancel the task.
    """

    def __init__(
        self,
        task: Standalone[TWorkflowInput, Any],
        *,
        parents: list[Standalone[TWorkflowInput, Any]] | None = None,
        wait_for: list[Condition | OrGroup] | None = None,
        skip_if: list[Condition | OrGroup] | None = None,
        cancel_if: list[Condition | OrGroup] | None = None,
    ) -> None:
        self.task = task
        self.parents = parents or []
        self.wait_for = flatten_conditions(wait_for or [])
        self.skip_if = flatten_conditions(skip_if or [])
        self.cancel_if = flatten_conditions(cancel_if or [])


class DynamicDag(Workflow[TWorkflowInput]):
    """
    A DAG of standalone tasks that are already registered, built at runtime. Create it once with
    `create`, then either save the created DAG's `workflow_id` and fetch it later with
    `hatchet.dynamic_dags.get`, or save `to_json` and rebuild it later without calling Hatchet with
    `hatchet.dynamic_dags.from_json`. Either way it can be run, scheduled, or have its runs listed like
    any other workflow. Every run's input is passed to each task.

    Create these with `hatchet.dynamic_dag`, `hatchet.dynamic_dags.get`, or `hatchet.dynamic_dags.from_json`.
    """

    def __init__(
        self,
        request: CreateWorkflowVersionRequest,
        tasks: Sequence[Standalone[TWorkflowInput, Any]],
        client: "Hatchet",
        workflow_id: str | None = None,
    ) -> None:
        if not tasks:
            raise ValueError("a dynamic dag must have at least one task")

        input_validator_types = {task.input_validator_type for task in tasks}

        if len(input_validator_types) > 1:
            raise ValueError(
                "every task in a dynamic dag must have the same input type, got "
                + ", ".join(str(t) for t in input_validator_types)
            )

        super().__init__(
            WorkflowConfig(
                name=request.name.removeprefix(client.config.namespace),
                input_validator=tasks[0]._config.input_validator,
            ),
            client,
        )

        self._request = request
        self._standalone_tasks = list(tasks)
        self.workflow_id = workflow_id
        """The DAG's workflow id, which is `None` until the DAG has been created."""

    def _to_proto(self) -> CreateWorkflowVersionRequest:
        return self._request

    def create(self) -> "DynamicDag[TWorkflowInput]":
        """
        Register this DAG with Hatchet so it can be run.

        Every task must already be registered by a worker. Replaces the DAG if a dynamic DAG with this name already exists, and raises if the name belongs to any other workflow.

        :returns: The DAG as Hatchet stored it, whose `workflow_id` or `to_json` can be saved to rebuild it later.
        """
        _check_engine_supports_dynamic_dags(self._client)
        response = self._client._admin_client.create_dynamic_dag(self._request)

        return DynamicDag(
            self._request,
            self._standalone_tasks,
            self._client,
            workflow_id=response.workflow_id,
        )

    async def aio_create(self) -> "DynamicDag[TWorkflowInput]":
        """
        Register this DAG with Hatchet so it can be run.

        Every task must already be registered by a worker. Replaces the DAG if a dynamic DAG with this name already exists, and raises if the name belongs to any other workflow.

        :returns: The DAG as Hatchet stored it, whose `workflow_id` or `to_json` can be saved to rebuild it later.
        """
        await _aio_check_engine_supports_dynamic_dags(self._client)
        response = await self._client._admin_client.aio_create_dynamic_dag(
            self._request
        )

        return DynamicDag(
            self._request,
            self._standalone_tasks,
            self._client,
            workflow_id=response.workflow_id,
        )

    def to_json(self) -> str:
        """
        Serialize this created DAG so it can be saved and rebuilt later with `hatchet.dynamic_dags.from_json`.

        :returns: The DAG and its `workflow_id` as JSON.
        :raises ValueError: If the DAG has not been created.
        """
        if self.workflow_id is None:
            raise ValueError("only a created dynamic dag can be serialized")

        return json_format.MessageToJson(
            DynamicDagProto(dag=self._request, workflow_id=self.workflow_id)
        )

    def get_task_output(
        self, result: dict[str, Any], task: Standalone[TWorkflowInput, R]
    ) -> R:
        """
        Get one task's output from the result of a run of this DAG.

        :param result: The result of a run of this DAG, as returned by `run` or `aio_run`.
        :param task: The standalone task whose output to get.

        :returns: The task's output, validated against its return type.
        :raises ValueError: If the task is not in this DAG.
        """
        if task not in self._standalone_tasks:
            raise ValueError(f"{task.name} is not in this dynamic dag")

        return task._extract_result(result)


def dynamic_dag_from_tasks(
    name: str,
    tasks: Sequence[DynamicDagTask[TWorkflowInput]],
    client: "Hatchet",
) -> "DynamicDag[TWorkflowInput]":
    if not tasks:
        raise ValueError("a dynamic dag must have at least one task")

    task_names = [t.task._task.name for t in tasks]

    if len(set(task_names)) != len(task_names):
        raise ValueError("a task can only appear once in a dynamic dag")

    for t in tasks:
        for parent in t.parents:
            if parent._task.name not in task_names:
                raise ValueError(
                    f"task {t.task._task.name!r} has parent {parent._task.name!r}, which is not in the dynamic dag"
                )

    input_validator = tasks[0].task._config.input_validator

    request = CreateWorkflowVersionRequest(
        name=client.config.namespace + name,
        input_json_schema=(
            json.dumps(input_validator.json_schema()).encode("utf-8")
            if input_validator is not None
            else None
        ),
        tasks=[
            CreateTaskOpts(
                readable_id=t.task._task.name,
                action=t.task._create_action_name(t.task._task),
                parents=[parent._task.name for parent in t.parents],
                conditions=build_task_conditions_proto(
                    wait_for=t.wait_for,
                    skip_if=t.skip_if,
                    cancel_if=t.cancel_if,
                    config=client.config,
                ),
            )
            for t in tasks
        ],
    )

    return DynamicDag(request, [t.task for t in tasks], client)


def dynamic_dag_from_proto(
    proto: DynamicDagProto,
    tasks: Sequence[Standalone[TWorkflowInput, Any]],
    client: "Hatchet",
) -> "DynamicDag[TWorkflowInput]":
    action_to_task = {t._create_action_name(t._task): t for t in tasks}
    dag_tasks: list[Standalone[TWorkflowInput, Any]] = []

    for task in proto.dag.tasks:
        standalone = action_to_task.get(task.action)

        if standalone is None:
            raise ValueError(
                f"the dynamic dag runs task {task.readable_id!r} (action {task.action!r}), which is not in `tasks`"
            )

        dag_tasks.append(standalone)

    return DynamicDag(proto.dag, dag_tasks, client, workflow_id=proto.workflow_id)


class DynamicDagsClient:
    """
    The dynamic DAGs client is a client for fetching dynamic DAGs created with `hatchet.dynamic_dag`, or rebuilding them from saved JSON.
    """

    def __init__(self, client: "Hatchet") -> None:
        self._client = client

    def get(
        self,
        workflow_id: str,
        *,
        tasks: Sequence[Standalone[TWorkflowInput, Any]],
    ) -> DynamicDag[TWorkflowInput]:
        """
        Fetch a `DynamicDag` by the `workflow_id` of the DAG `create` returned, to run, schedule, or list runs of it.

        :param workflow_id: The `workflow_id` of the created DAG.

        :param tasks: The standalone tasks the DAG runs. Raises a `ValueError` if the DAG runs a task that is not in this list.

        :returns: The `DynamicDag`.
        """
        _check_engine_supports_dynamic_dags(self._client)

        return dynamic_dag_from_proto(
            self._client._admin_client.get_dynamic_dag(workflow_id), tasks, self._client
        )

    async def aio_get(
        self,
        workflow_id: str,
        *,
        tasks: Sequence[Standalone[TWorkflowInput, Any]],
    ) -> DynamicDag[TWorkflowInput]:
        """
        Fetch a `DynamicDag` by the `workflow_id` of the DAG `create` returned, to run, schedule, or list runs of it.

        :param workflow_id: The `workflow_id` of the created DAG.

        :param tasks: The standalone tasks the DAG runs. Raises a `ValueError` if the DAG runs a task that is not in this list.

        :returns: The `DynamicDag`.
        """
        return await asyncio.to_thread(lambda: self.get(workflow_id, tasks=tasks))

    def from_json(
        self,
        dag_json: str | bytes,
        *,
        tasks: Sequence[Standalone[TWorkflowInput, Any]],
    ) -> DynamicDag[TWorkflowInput]:
        """
        Rebuild a created `DynamicDag` from the output of its `to_json`, without calling Hatchet, to run, schedule, or list runs of it.

        :param dag_json: The output of `DynamicDag.to_json`.

        :param tasks: The standalone tasks the DAG runs. Raises a `ValueError` if the DAG runs a task that is not in this list.

        :returns: The `DynamicDag`.
        """
        return dynamic_dag_from_proto(
            json_format.Parse(dag_json, DynamicDagProto()), tasks, self._client
        )
