import asyncio
import builtins
from datetime import datetime
from typing import TYPE_CHECKING, Literal

from pydantic import BaseModel, Field, field_validator

if TYPE_CHECKING:
    from hatchet_sdk.clients.rest.api.workflow_api import WorkflowApi
    from hatchet_sdk.clients.rest.api.workflow_run_api import WorkflowRunApi

from hatchet_sdk.clients.rest.api_client import ApiClient
from hatchet_sdk.clients.rest.models.create_cron_workflow_trigger_request import (
    CreateCronWorkflowTriggerRequest,
)
from hatchet_sdk.clients.rest.models.cron_workflows import CronWorkflows
from hatchet_sdk.clients.rest.models.cron_workflows_method import CronWorkflowsMethod
from hatchet_sdk.clients.rest.models.cron_workflows_order_by_field import (
    CronWorkflowsOrderByField,
)
from hatchet_sdk.clients.rest.models.workflow_run_order_by_direction import (
    WorkflowRunOrderByDirection,
)
from hatchet_sdk.clients.rest.tenacity_utils import tenacity_retry
from hatchet_sdk.clients.v1.api_client import (
    BaseRestClient,
    maybe_additional_metadata_to_kv,
)
from hatchet_sdk.types.ordering import OrderByDirection
from hatchet_sdk.types.priority import Priority, priority_from_int, priority_to_int
from hatchet_sdk.utils.literals import convert_literal_using_mapping
from hatchet_sdk.utils.typing import JSONSerializableMapping

CronOrderByField = Literal["name", "created_at"]

_ORDER_BY_FIELD_TO_REST: dict[CronOrderByField, CronWorkflowsOrderByField] = {
    "name": CronWorkflowsOrderByField.NAME,
    "created_at": CronWorkflowsOrderByField.CREATEDAT,
}
_ORDER_BY_DIRECTION_TO_REST: dict[OrderByDirection, WorkflowRunOrderByDirection] = {
    "asc": WorkflowRunOrderByDirection.ASC,
    "desc": WorkflowRunOrderByDirection.DESC,
}


class CreateCronTriggerConfig(BaseModel):
    """
    Schema for creating a workflow run triggered by a cron.
    """

    expression: str
    input: JSONSerializableMapping = Field(default_factory=dict)
    additional_metadata: JSONSerializableMapping = Field(default_factory=dict)

    @field_validator("expression")
    @classmethod
    def validate_cron_expression(cls, v: str) -> str:
        """
        Validates the cron expression to ensure it adheres to the expected format.

        :param v: The cron expression to validate.

        :raises ValueError: If the expression is invalid

        :return: The validated cron expression.
        """
        if not v:
            raise ValueError("Cron expression is required")

        ## allow cron aliases
        if (alias := v.strip()) in {
            "@yearly",
            "@annually",
            "@monthly",
            "@weekly",
            "@daily",
            "@hourly",
        }:
            return alias

        parts = v.split()
        if len(parts) not in (5, 6):
            raise ValueError(
                "Cron expression must have 5 or 6 parts: minute hour day month weekday"
            )

        return v


class CronTrigger(BaseModel):
    id: str
    created_at: datetime
    updated_at: datetime
    tenant_id: str
    workflow_id: str
    workflow_version_id: str
    workflow_name: str
    name: str | None = None
    expression: str
    input: JSONSerializableMapping
    additional_metadata: JSONSerializableMapping
    enabled: bool
    method: CronWorkflowsMethod = Field(
        description="`DEFAULT` for a cron declared on the workflow with `on_crons`, `API` for one created with `hatchet.crons.create`."
    )
    priority: Priority | None = None

    @classmethod
    def from_rest_model(cls, rest_cron: CronWorkflows) -> "CronTrigger":
        return cls(
            id=rest_cron.metadata.id,
            created_at=rest_cron.metadata.created_at,
            updated_at=rest_cron.metadata.updated_at,
            tenant_id=rest_cron.tenant_id,
            workflow_id=rest_cron.workflow_id,
            workflow_version_id=rest_cron.workflow_version_id,
            workflow_name=rest_cron.workflow_name,
            name=rest_cron.name,
            expression=rest_cron.cron,
            input=rest_cron.input or {},
            additional_metadata=rest_cron.additional_metadata or {},
            enabled=rest_cron.enabled,
            method=rest_cron.method,
            priority=(
                priority_from_int(rest_cron.priority)
                if rest_cron.priority is not None
                else None
            ),
        )


class CronClient(BaseRestClient):
    """
    The cron client is a client for managing cron workflows within Hatchet.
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
        cron_name: str,
        expression: str,
        *,
        input: JSONSerializableMapping,
        additional_metadata: JSONSerializableMapping,
        priority: Priority | None = None,
    ) -> CronTrigger:
        """
        Create a new workflow cron trigger.

        :param workflow_name: The name of the workflow to trigger.
        :param cron_name: The name of the cron trigger.
        :param expression: The cron expression defining the schedule.
        :param input: The input data for the cron workflow.
        :param additional_metadata: Additional metadata associated with the cron trigger.
        :param priority: The priority of the cron workflow trigger.

        :return: The created cron trigger.
        """

        validated_input = CreateCronTriggerConfig(
            expression=expression, input=input, additional_metadata=additional_metadata
        )

        with self.client() as client:
            rest_cron = self._wra(client).cron_workflow_trigger_create(
                tenant=self.client_config.tenant_id,
                workflow=self.client_config.apply_namespace(workflow_name),
                create_cron_workflow_trigger_request=CreateCronWorkflowTriggerRequest(
                    cronName=cron_name,
                    cronExpression=validated_input.expression,
                    input=validated_input.input,
                    additionalMetadata=validated_input.additional_metadata,
                    priority=(
                        priority_to_int(priority) if priority is not None else None
                    ),
                ),
            )

        return self._cron_trigger_with_decrypted_input(rest_cron)

    async def aio_create(
        self,
        workflow_name: str,
        cron_name: str,
        expression: str,
        *,
        input: JSONSerializableMapping,
        additional_metadata: JSONSerializableMapping,
        priority: Priority | None = None,
    ) -> CronTrigger:
        """
        Create a new workflow cron trigger.

        :param workflow_name: The name of the workflow to trigger.
        :param cron_name: The name of the cron trigger.
        :param expression: The cron expression defining the schedule.
        :param input: The input data for the cron workflow.
        :param additional_metadata: Additional metadata associated with the cron trigger.
        :param priority: The priority of the cron workflow trigger.

        :return: The created cron trigger.
        """
        return await asyncio.to_thread(
            self.create,
            workflow_name,
            cron_name,
            expression,
            input=input,
            additional_metadata=additional_metadata,
            priority=priority,
        )

    def delete(self, cron_id: str) -> None:
        """
        Delete a workflow cron trigger.

        :param cron_id: The ID of the cron trigger to delete.
        :return: None
        """
        with self.client() as client:
            self._wa(client).workflow_cron_delete(
                tenant=self.client_config.tenant_id, cron_workflow=str(cron_id)
            )

    async def aio_delete(self, cron_id: str) -> None:
        """
        Delete a workflow cron trigger.

        :param cron_id: The ID of the cron trigger to delete.
        :return: None
        """
        return await asyncio.to_thread(self.delete, cron_id)

    async def aio_list(
        self,
        *,
        offset: int | None = None,
        limit: int | None = None,
        workflow_id: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        order_by_field: CronOrderByField | None = None,
        order_by_direction: OrderByDirection | None = None,
        workflow_name: str | None = None,
        cron_name: str | None = None,
    ) -> builtins.list[CronTrigger]:
        """
        Retrieve a list of all workflow cron triggers matching the criteria.

        :param offset: The offset to start the list from.
        :param limit: The maximum number of items to return.
        :param workflow_id: The ID of the workflow to filter by.
        :param additional_metadata: Filter by additional metadata keys.
        :param order_by_field: The field to order the list by.
        :param order_by_direction: The direction to order the list by.
        :param workflow_name: The name of the workflow to filter by.
        :param cron_name: The name of the cron trigger to filter by.

        :return: A list of cron triggers.
        """
        return await asyncio.to_thread(
            self.list,
            offset=offset,
            limit=limit,
            workflow_id=workflow_id,
            additional_metadata=additional_metadata,
            order_by_field=order_by_field,
            order_by_direction=order_by_direction,
            workflow_name=workflow_name,
            cron_name=cron_name,
        )

    def list(
        self,
        *,
        offset: int | None = None,
        limit: int | None = None,
        workflow_id: str | None = None,
        additional_metadata: JSONSerializableMapping | None = None,
        order_by_field: CronOrderByField | None = None,
        order_by_direction: OrderByDirection | None = None,
        workflow_name: str | None = None,
        cron_name: str | None = None,
    ) -> builtins.list[CronTrigger]:
        """
        Retrieve a list of all workflow cron triggers matching the criteria.

        :param offset: The offset to start the list from.
        :param limit: The maximum number of items to return.
        :param workflow_id: The ID of the workflow to filter by.
        :param additional_metadata: Filter by additional metadata keys.
        :param order_by_field: The field to order the list by.
        :param order_by_direction: The direction to order the list by.
        :param workflow_name: The name of the workflow to filter by.
        :param cron_name: The name of the cron trigger to filter by.

        :return: A list of cron triggers.
        """
        with self.client() as client:
            cron_workflow_list = tenacity_retry(
                self._wa(client).cron_workflow_list,
                self.client_config.tenacity,
            )
            cwl = cron_workflow_list(
                tenant=self.client_config.tenant_id,
                offset=offset,
                limit=limit,
                workflow_id=workflow_id,
                additional_metadata=maybe_additional_metadata_to_kv(
                    additional_metadata
                ),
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
                workflow_name=workflow_name,
                cron_name=cron_name,
            )

            return [
                self._cron_trigger_with_decrypted_input(cron) for cron in cwl.rows or []
            ]

    def _cron_trigger_with_decrypted_input(
        self, rest_cron: CronWorkflows
    ) -> CronTrigger:
        rest_cron.input = self._decrypt_or_omit_payload(rest_cron.input)

        return CronTrigger.from_rest_model(rest_cron)

    def get(self, cron_id: str) -> CronTrigger:
        """
        Retrieve a specific workflow cron trigger by ID.

        :param cron_id: The ID of the cron trigger to retrieve.
        :return: The requested cron trigger.
        """
        with self.client() as client:
            workflow_cron_get = tenacity_retry(
                self._wa(client).workflow_cron_get, self.client_config.tenacity
            )
            return self._cron_trigger_with_decrypted_input(
                workflow_cron_get(
                    tenant=self.client_config.tenant_id, cron_workflow=str(cron_id)
                )
            )

    async def aio_get(self, cron_id: str) -> CronTrigger:
        """
        Retrieve a specific workflow cron trigger by ID.

        :param cron_id: The ID of the cron trigger to retrieve.
        :return: The requested cron trigger.
        """
        return await asyncio.to_thread(self.get, cron_id)
