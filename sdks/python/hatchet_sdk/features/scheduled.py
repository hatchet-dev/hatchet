import asyncio
import builtins
import datetime
from typing import TYPE_CHECKING, Literal

from pydantic import BaseModel, Field

if TYPE_CHECKING:
    from hatchet_sdk.clients.rest.api.workflow_api import WorkflowApi
    from hatchet_sdk.clients.rest.api.workflow_run_api import WorkflowRunApi

from hatchet_sdk.clients.rest.api_client import ApiClient
from hatchet_sdk.clients.rest.models.schedule_workflow_run_request import (
    ScheduleWorkflowRunRequest,
)
from hatchet_sdk.clients.rest.models.scheduled_run_status import ScheduledRunStatus
from hatchet_sdk.clients.rest.models.scheduled_workflows import ScheduledWorkflows
from hatchet_sdk.clients.rest.models.scheduled_workflows_bulk_delete_filter import (
    ScheduledWorkflowsBulkDeleteFilter,
)
from hatchet_sdk.clients.rest.models.scheduled_workflows_bulk_delete_request import (
    ScheduledWorkflowsBulkDeleteRequest,
)
from hatchet_sdk.clients.rest.models.scheduled_workflows_bulk_delete_response import (
    ScheduledWorkflowsBulkDeleteResponse,
)
from hatchet_sdk.clients.rest.models.scheduled_workflows_bulk_update_item import (
    ScheduledWorkflowsBulkUpdateItem,
)
from hatchet_sdk.clients.rest.models.scheduled_workflows_bulk_update_request import (
    ScheduledWorkflowsBulkUpdateRequest,
)
from hatchet_sdk.clients.rest.models.scheduled_workflows_bulk_update_response import (
    ScheduledWorkflowsBulkUpdateResponse,
)
from hatchet_sdk.clients.rest.models.scheduled_workflows_method import (
    ScheduledWorkflowsMethod,
)
from hatchet_sdk.clients.rest.models.scheduled_workflows_order_by_field import (
    ScheduledWorkflowsOrderByField,
)
from hatchet_sdk.clients.rest.models.update_scheduled_workflow_run_request import (
    UpdateScheduledWorkflowRunRequest,
)
from hatchet_sdk.clients.rest.models.workflow_run_order_by_direction import (
    WorkflowRunOrderByDirection,
)
from hatchet_sdk.clients.rest.models.workflow_run_status import WorkflowRunStatus
from hatchet_sdk.clients.rest.tenacity_utils import tenacity_retry
from hatchet_sdk.clients.v1.api_client import (
    BaseRestClient,
    maybe_additional_metadata_to_kv,
)
from hatchet_sdk.types.ordering import OrderByDirection
from hatchet_sdk.types.priority import Priority, priority_from_int
from hatchet_sdk.types.run_status import RunStatus
from hatchet_sdk.utils.literals import convert_literal_using_mapping
from hatchet_sdk.utils.typing import JSONSerializableMapping

_WORKFLOW_RUN_STATUS_TO_RUN_STATUS: dict[WorkflowRunStatus, RunStatus] = {
    WorkflowRunStatus.PENDING: "QUEUED",
    WorkflowRunStatus.QUEUED: "QUEUED",
    WorkflowRunStatus.BACKOFF: "QUEUED",
    WorkflowRunStatus.RUNNING: "RUNNING",
    WorkflowRunStatus.SUCCEEDED: "COMPLETED",
    WorkflowRunStatus.FAILED: "FAILED",
    WorkflowRunStatus.CANCELLED: "CANCELLED",
}

ScheduledRunStatusFilter = RunStatus | Literal["SCHEDULED"]

_RUN_STATUS_TO_SCHEDULED_RUN_STATUSES: dict[
    ScheduledRunStatusFilter, list[ScheduledRunStatus]
] = {
    "SCHEDULED": [ScheduledRunStatus.SCHEDULED],
    "QUEUED": [ScheduledRunStatus.PENDING, ScheduledRunStatus.QUEUED],
    "RUNNING": [ScheduledRunStatus.RUNNING],
    "COMPLETED": [ScheduledRunStatus.SUCCEEDED],
    "FAILED": [ScheduledRunStatus.FAILED],
    "CANCELLED": [ScheduledRunStatus.CANCELLED],
}


ScheduledRunOrderByField = Literal["trigger_at", "created_at"]

_ORDER_BY_FIELD_TO_REST: dict[
    ScheduledRunOrderByField, ScheduledWorkflowsOrderByField
] = {
    "trigger_at": ScheduledWorkflowsOrderByField.TRIGGERAT,
    "created_at": ScheduledWorkflowsOrderByField.CREATEDAT,
}
_ORDER_BY_DIRECTION_TO_REST: dict[OrderByDirection, WorkflowRunOrderByDirection] = {
    "asc": WorkflowRunOrderByDirection.ASC,
    "desc": WorkflowRunOrderByDirection.DESC,
}


class ScheduledRun(BaseModel):
    id: str
    created_at: datetime.datetime
    updated_at: datetime.datetime
    tenant_id: str
    workflow_id: str
    workflow_version_id: str
    workflow_name: str
    trigger_at: datetime.datetime
    input: JSONSerializableMapping
    additional_metadata: JSONSerializableMapping
    method: ScheduledWorkflowsMethod = Field(
        description="`DEFAULT` for a run scheduled when the workflow was declared, `API` for one scheduled through the API, such as with `schedule` or `hatchet.scheduled.create`."
    )
    priority: Priority | None = None
    workflow_run_id: str | None = Field(
        default=None,
        description="The ID of the workflow run the schedule triggered. None until it has triggered.",
    )
    workflow_run_name: str | None = None
    workflow_run_created_at: datetime.datetime | None = None
    workflow_run_status: RunStatus | None = Field(
        default=None,
        description="The status of the workflow run the schedule triggered. None until it has triggered.",
    )

    @classmethod
    def from_rest_model(cls, rest_scheduled: ScheduledWorkflows) -> "ScheduledRun":
        return cls(
            id=rest_scheduled.metadata.id,
            created_at=rest_scheduled.metadata.created_at,
            updated_at=rest_scheduled.metadata.updated_at,
            tenant_id=rest_scheduled.tenant_id,
            workflow_id=rest_scheduled.workflow_id,
            workflow_version_id=rest_scheduled.workflow_version_id,
            workflow_name=rest_scheduled.workflow_name,
            trigger_at=rest_scheduled.trigger_at,
            input=rest_scheduled.input or {},
            additional_metadata=rest_scheduled.additional_metadata or {},
            method=rest_scheduled.method,
            priority=(
                priority_from_int(rest_scheduled.priority)
                if rest_scheduled.priority is not None
                else None
            ),
            workflow_run_id=rest_scheduled.workflow_run_id,
            workflow_run_name=rest_scheduled.workflow_run_name,
            workflow_run_created_at=rest_scheduled.workflow_run_created_at,
            workflow_run_status=(
                _WORKFLOW_RUN_STATUS_TO_RUN_STATUS[rest_scheduled.workflow_run_status]
                if rest_scheduled.workflow_run_status is not None
                else None
            ),
        )


class ScheduledClient(BaseRestClient):
    """
    The scheduled client is a client for managing scheduled workflows within Hatchet.
    """

    def _wra(self, client: ApiClient) -> "WorkflowRunApi":
        from hatchet_sdk.clients.rest.api.workflow_run_api import WorkflowRunApi

        return WorkflowRunApi(client)

    def _wa(self, client: ApiClient) -> "WorkflowApi":
        from hatchet_sdk.clients.rest.api.workflow_api import WorkflowApi

        return WorkflowApi(client)

    def create(
        self,
        workflow_name: str,
        trigger_at: datetime.datetime,
        *,
        input: JSONSerializableMapping,
        additional_metadata: JSONSerializableMapping,
    ) -> ScheduledRun:
        """
        Creates a new scheduled workflow run.

        IMPORTANT: It's preferable to use `Workflow.run` (and similar) to trigger workflows if possible. This method is intended to be an escape hatch. For more details, see [the documentation](https://docs.hatchet.run/sdks/python/runnables#workflow).

        :param workflow_name: The name of the workflow to schedule.
        :param trigger_at: The datetime when the run should be triggered.
        :param input: The input data for the scheduled workflow.
        :param additional_metadata: Additional metadata associated with the future run as a key-value pair.

        :return: The created scheduled run.
        """
        with self.client() as client:
            rest_scheduled = self._wra(client).scheduled_workflow_run_create(
                tenant=self.client_config.tenant_id,
                workflow=self.client_config.apply_namespace(workflow_name),
                schedule_workflow_run_request=ScheduleWorkflowRunRequest(
                    triggerAt=trigger_at,
                    input=input,
                    additionalMetadata=additional_metadata,
                ),
            )

        return self._scheduled_run_with_decrypted_input(rest_scheduled)

    async def aio_create(
        self,
        workflow_name: str,
        trigger_at: datetime.datetime,
        *,
        input: JSONSerializableMapping,
        additional_metadata: JSONSerializableMapping,
    ) -> ScheduledRun:
        """
        Creates a new scheduled workflow run.

        IMPORTANT: It's preferable to use `Workflow.run` (and similar) to trigger workflows if possible. This method is intended to be an escape hatch. For more details, see [the documentation](https://docs.hatchet.run/sdks/python/runnables#workflow).

        :param workflow_name: The name of the workflow to schedule.
        :param trigger_at: The datetime when the run should be triggered.
        :param input: The input data for the scheduled workflow.
        :param additional_metadata: Additional metadata associated with the future run as a key-value pair.

        :return: The created scheduled run.
        """

        return await asyncio.to_thread(
            self.create,
            workflow_name,
            trigger_at,
            input=input,
            additional_metadata=additional_metadata,
        )

    def delete(self, scheduled_id: str) -> None:
        """
        Deletes a scheduled workflow run by its ID.

        :param scheduled_id: The ID of the scheduled workflow run to delete.
        :return: None
        """
        with self.client() as client:
            self._wa(client).workflow_scheduled_delete(
                tenant=self.client_config.tenant_id,
                scheduled_workflow_run=scheduled_id,
            )

    async def aio_delete(self, scheduled_id: str) -> None:
        """
        Deletes a scheduled workflow run by its ID.

        :param scheduled_id: The ID of the scheduled workflow run to delete.
        :return: None
        """
        await asyncio.to_thread(self.delete, scheduled_id)

    def update(
        self,
        scheduled_id: str,
        trigger_at: datetime.datetime,
    ) -> ScheduledRun:
        """
        Reschedule a scheduled workflow run by its ID.

        Note: the server may reject rescheduling if the scheduled run has already
        triggered, or if it was created via code definition (not via API).

        :param scheduled_id: The ID of the scheduled workflow run to reschedule.
        :param trigger_at: The datetime when the run should be triggered.
        :return: The updated scheduled run.
        """
        with self.client() as client:
            rest_scheduled = self._wa(client).workflow_scheduled_update(
                tenant=self.client_config.tenant_id,
                scheduled_workflow_run=scheduled_id,
                update_scheduled_workflow_run_request=UpdateScheduledWorkflowRunRequest(
                    triggerAt=trigger_at
                ),
            )

        return self._scheduled_run_with_decrypted_input(rest_scheduled)

    async def aio_update(
        self,
        scheduled_id: str,
        trigger_at: datetime.datetime,
    ) -> ScheduledRun:
        """
        Reschedule a scheduled workflow run by its ID.

        :param scheduled_id: The ID of the scheduled workflow run to reschedule.
        :param trigger_at: The datetime when the run should be triggered.
        :return: The updated scheduled run.
        """
        return await asyncio.to_thread(self.update, scheduled_id, trigger_at)

    def bulk_delete(
        self,
        *,
        scheduled_ids: builtins.list[str] | None = None,
        workflow_id: str | None = None,
        parent_workflow_run_id: str | None = None,
        parent_task_run_id: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
    ) -> ScheduledWorkflowsBulkDeleteResponse:
        """
        Bulk delete scheduled workflow runs.

        Provide either:
        - `scheduled_ids` (explicit list of scheduled run IDs), or
        - one or more filter fields (`workflow_id`, `parent_workflow_run_id`, `parent_task_run_id`,
          `additional_metadata`)

        :param scheduled_ids: Explicit list of scheduled workflow run IDs to delete.
        :param workflow_id: Filter by workflow ID.
        :param parent_workflow_run_id: Filter by parent workflow run ID.
        :param parent_task_run_id: Filter by the ID of the parent task run.
        :param additional_metadata: Filter by additional metadata key/value pairs.
        :return: The bulk delete response containing deleted IDs and per-item errors.
        :raises ValueError: If neither `scheduled_ids` nor any filter field is provided.
        """

        has_filter = any(
            v is not None
            for v in (
                workflow_id,
                parent_workflow_run_id,
                parent_task_run_id,
                additional_metadata,
            )
        )

        if not scheduled_ids and not has_filter:
            raise ValueError(
                "bulk_delete requires either scheduled_ids or at least one filter field."
            )

        filter_obj = None
        if has_filter:
            filter_obj = ScheduledWorkflowsBulkDeleteFilter(
                workflowId=workflow_id,
                parentWorkflowRunId=parent_workflow_run_id,
                parentStepRunId=parent_task_run_id,
                additionalMetadata=maybe_additional_metadata_to_kv(additional_metadata),
            )

        with self.client() as client:
            return self._wa(client).workflow_scheduled_bulk_delete(
                tenant=self.client_config.tenant_id,
                scheduled_workflows_bulk_delete_request=ScheduledWorkflowsBulkDeleteRequest(
                    scheduledWorkflowRunIds=scheduled_ids,
                    filter=filter_obj,
                ),
            )

    async def aio_bulk_delete(
        self,
        *,
        scheduled_ids: builtins.list[str] | None = None,
        workflow_id: str | None = None,
        parent_workflow_run_id: str | None = None,
        parent_task_run_id: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
    ) -> ScheduledWorkflowsBulkDeleteResponse:
        """
        Bulk delete scheduled workflow runs.

        :param scheduled_ids: Explicit list of scheduled workflow run IDs to delete.
        :param workflow_id: Filter by workflow ID.
        :param parent_workflow_run_id: Filter by parent workflow run ID.
        :param parent_task_run_id: Filter by the ID of the parent task run.
        :param additional_metadata: Filter by additional metadata key/value pairs.
        :return: The bulk delete response containing deleted IDs and per-item errors.
        """
        return await asyncio.to_thread(
            self.bulk_delete,
            scheduled_ids=scheduled_ids,
            workflow_id=workflow_id,
            parent_workflow_run_id=parent_workflow_run_id,
            parent_task_run_id=parent_task_run_id,
            additional_metadata=additional_metadata,
        )

    def bulk_update(
        self,
        updates: (
            builtins.list[ScheduledWorkflowsBulkUpdateItem]
            | builtins.list[tuple[str, datetime.datetime]]
        ),
    ) -> ScheduledWorkflowsBulkUpdateResponse:
        """
        Bulk reschedule scheduled workflow runs.

        :param updates: Either:
          - a list of `(scheduled_id, trigger_at)` tuples, or
          - a list of `ScheduledWorkflowsBulkUpdateItem` objects
        :return: The bulk update response containing updated IDs and per-item errors.
        """
        update_items: list[ScheduledWorkflowsBulkUpdateItem] = []
        for u in updates:
            if isinstance(u, ScheduledWorkflowsBulkUpdateItem):
                update_items.append(u)
            else:
                scheduled_id, trigger_at = u
                update_items.append(
                    ScheduledWorkflowsBulkUpdateItem(
                        id=scheduled_id, triggerAt=trigger_at
                    )
                )

        with self.client() as client:
            return self._wa(client).workflow_scheduled_bulk_update(
                tenant=self.client_config.tenant_id,
                scheduled_workflows_bulk_update_request=ScheduledWorkflowsBulkUpdateRequest(
                    updates=update_items
                ),
            )

    async def aio_bulk_update(
        self,
        updates: (
            builtins.list[ScheduledWorkflowsBulkUpdateItem]
            | builtins.list[tuple[str, datetime.datetime]]
        ),
    ) -> ScheduledWorkflowsBulkUpdateResponse:
        """
        Bulk reschedule scheduled workflow runs.

        See `bulk_update` for parameter details.
        """
        return await asyncio.to_thread(self.bulk_update, updates)

    async def aio_list(
        self,
        *,
        offset: int | None = None,
        limit: int | None = None,
        workflow_id: str | None = None,
        parent_workflow_run_id: str | None = None,
        statuses: builtins.list[ScheduledRunStatusFilter] | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        order_by_field: ScheduledRunOrderByField | None = None,
        order_by_direction: OrderByDirection | None = None,
    ) -> builtins.list[ScheduledRun]:
        """
        Retrieves a list of scheduled workflows based on provided filters.

        :param offset: The offset to use in pagination.
        :param limit: The maximum number of scheduled workflows to return.
        :param workflow_id: The ID of the workflow to filter by.
        :param parent_workflow_run_id: The ID of the parent workflow run to filter by.
        :param statuses: The statuses of the triggered runs to filter by. `SCHEDULED` matches schedules that have not triggered a run yet.
        :param additional_metadata: Additional metadata to filter by.
        :param order_by_field: The field to order the results by.
        :param order_by_direction: The direction to order the results by.

        :return: A list of scheduled runs matching the provided filters.
        """
        return await asyncio.to_thread(
            self.list,
            offset=offset,
            limit=limit,
            workflow_id=workflow_id,
            additional_metadata=additional_metadata,
            order_by_field=order_by_field,
            order_by_direction=order_by_direction,
            parent_workflow_run_id=parent_workflow_run_id,
            statuses=statuses,
        )

    def list(
        self,
        *,
        offset: int | None = None,
        limit: int | None = None,
        workflow_id: str | None = None,
        parent_workflow_run_id: str | None = None,
        statuses: builtins.list[ScheduledRunStatusFilter] | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        order_by_field: ScheduledRunOrderByField | None = None,
        order_by_direction: OrderByDirection | None = None,
    ) -> builtins.list[ScheduledRun]:
        """
        Retrieves a list of scheduled workflows based on provided filters.

        :param offset: The offset to use in pagination.
        :param limit: The maximum number of scheduled workflows to return.
        :param workflow_id: The ID of the workflow to filter by.
        :param parent_workflow_run_id: The ID of the parent workflow run to filter by.
        :param statuses: The statuses of the triggered runs to filter by. `SCHEDULED` matches schedules that have not triggered a run yet.
        :param additional_metadata: Additional metadata to filter by.
        :param order_by_field: The field to order the results by.
        :param order_by_direction: The direction to order the results by.

        :return: A list of scheduled runs matching the provided filters.
        """
        with self.client() as client:
            workflow_scheduled_list = tenacity_retry(
                self._wa(client).workflow_scheduled_list, self.client_config.tenacity
            )
            wsl = workflow_scheduled_list(
                tenant=self.client_config.tenant_id,
                offset=offset,
                limit=limit,
                order_by_field=(
                    convert_literal_using_mapping(
                        order_by_field, _ORDER_BY_FIELD_TO_REST, "order_by_field"
                    )
                    if order_by_field is not None
                    else None
                ),
                order_by_direction=(
                    convert_literal_using_mapping(
                        order_by_direction,
                        _ORDER_BY_DIRECTION_TO_REST,
                        "order_by_direction",
                    )
                    if order_by_direction is not None
                    else None
                ),
                workflow_id=workflow_id,
                additional_metadata=maybe_additional_metadata_to_kv(
                    additional_metadata
                ),
                parent_workflow_run_id=parent_workflow_run_id,
                statuses=(
                    [
                        scheduled_run_status
                        for status in statuses
                        for scheduled_run_status in convert_literal_using_mapping(
                            status, _RUN_STATUS_TO_SCHEDULED_RUN_STATUSES, "statuses"
                        )
                    ]
                    if statuses is not None
                    else None
                ),
            )

            return [
                self._scheduled_run_with_decrypted_input(scheduled)
                for scheduled in wsl.rows or []
            ]

    def _scheduled_run_with_decrypted_input(
        self, rest_scheduled: ScheduledWorkflows
    ) -> ScheduledRun:
        rest_scheduled.input = self._decrypt_or_omit_payload(rest_scheduled.input)

        return ScheduledRun.from_rest_model(rest_scheduled)

    def get(self, scheduled_id: str) -> ScheduledRun:
        """
        Retrieves a specific scheduled workflow by scheduled run trigger ID.

        :param scheduled_id: The scheduled workflow trigger ID to retrieve.
        :return: The requested scheduled run.
        """

        with self.client() as client:
            workflow_scheduled_get = tenacity_retry(
                self._wa(client).workflow_scheduled_get, self.client_config.tenacity
            )
            return self._scheduled_run_with_decrypted_input(
                workflow_scheduled_get(
                    tenant=self.client_config.tenant_id,
                    scheduled_workflow_run=scheduled_id,
                )
            )

    async def aio_get(self, scheduled_id: str) -> ScheduledRun:
        """
        Retrieves a specific scheduled workflow by scheduled run trigger ID.

        :param scheduled_id: The scheduled workflow trigger ID to retrieve.
        :return: The requested scheduled run.
        """
        return await asyncio.to_thread(self.get, scheduled_id)
