from __future__ import annotations

import asyncio
import builtins
from datetime import datetime
from typing import TYPE_CHECKING, Annotated, Any, Literal

from pydantic import BaseModel, Field

from hatchet_sdk.clients.rest.models.v1_create_outbound_webhook_request import (
    V1CreateOutboundWebhookRequest,
)
from hatchet_sdk.clients.rest.models.v1_create_outbound_webhook_request_api_key import (
    V1CreateOutboundWebhookRequestAPIKey,
)
from hatchet_sdk.clients.rest.models.v1_create_outbound_webhook_request_basic_auth import (
    V1CreateOutboundWebhookRequestBasicAuth,
)
from hatchet_sdk.clients.rest.models.v1_create_outbound_webhook_request_hmac import (
    V1CreateOutboundWebhookRequestHMAC,
)
from hatchet_sdk.clients.rest.models.v1_create_webhook_request import (
    V1CreateWebhookRequest,
)
from hatchet_sdk.clients.rest.models.v1_create_webhook_request_api_key import (
    V1CreateWebhookRequestAPIKey,
)
from hatchet_sdk.clients.rest.models.v1_create_webhook_request_base import (
    V1CreateWebhookRequestBase,
)
from hatchet_sdk.clients.rest.models.v1_create_webhook_request_basic_auth import (
    V1CreateWebhookRequestBasicAuth,
)
from hatchet_sdk.clients.rest.models.v1_create_webhook_request_hmac import (
    V1CreateWebhookRequestHMAC,
)
from hatchet_sdk.clients.rest.models.v1_outbound_webhook_event_type import (
    V1OutboundWebhookEventType,
)
from hatchet_sdk.clients.rest.models.v1_update_webhook_request import (
    V1UpdateWebhookRequest,
)
from hatchet_sdk.clients.rest.models.v1_webhook_api_key_auth import V1WebhookAPIKeyAuth
from hatchet_sdk.clients.rest.models.v1_webhook_auth_type import V1WebhookAuthType
from hatchet_sdk.clients.rest.models.v1_webhook_basic_auth import V1WebhookBasicAuth
from hatchet_sdk.clients.rest.models.v1_webhook_hmac_algorithm import (
    V1WebhookHMACAlgorithm,
)
from hatchet_sdk.clients.rest.models.v1_webhook_hmac_auth import V1WebhookHMACAuth
from hatchet_sdk.clients.rest.models.v1_webhook_hmac_encoding import (
    V1WebhookHMACEncoding,
)
from hatchet_sdk.clients.rest.models.v1_webhook_source_name import (
    V1WebhookSourceName,
)
from hatchet_sdk.clients.rest.tenacity_utils import tenacity_retry
from hatchet_sdk.clients.v1.api_client import BaseRestClient

if TYPE_CHECKING:
    from hatchet_sdk.clients.rest.api.webhook_api import WebhookApi
    from hatchet_sdk.clients.rest.api_client import ApiClient
    from hatchet_sdk.clients.rest.models.v1_outbound_webhook import V1OutboundWebhook
    from hatchet_sdk.clients.rest.models.v1_webhook import V1Webhook

WebhookSourceName = Literal["GENERIC", "GITHUB", "STRIPE", "SLACK", "LINEAR", "SVIX"]
WebhookHMACAlgorithm = Literal["SHA1", "SHA256", "SHA512", "MD5"]
WebhookHMACEncoding = Literal["HEX", "BASE64", "BASE64URL"]
OutboundWebhookEventType = Literal[
    "task-started", "task-completed", "task-failed", "task-cancelled"
]


class TaskWebhookData(BaseModel):
    task_id: str
    workflow_id: str
    retry_count: int


class TaskStartedWebhookData(TaskWebhookData):
    worker_id: str | None
    assigned_at: datetime | None
    acked_at: datetime


class TaskCompletedWebhookData(TaskWebhookData):
    pass


class TaskFailedWebhookData(TaskWebhookData):
    pass


class TaskCancelledWebhookData(TaskWebhookData):
    pass


class TaskStartedWebhookPayload(BaseModel):
    event_type: Literal["task-started"]
    data: TaskStartedWebhookData


class TaskCompletedWebhookPayload(BaseModel):
    event_type: Literal["task-completed"]
    data: TaskCompletedWebhookData


class TaskFailedWebhookPayload(BaseModel):
    event_type: Literal["task-failed"]
    data: TaskFailedWebhookData


class TaskCancelledWebhookPayload(BaseModel):
    event_type: Literal["task-cancelled"]
    data: TaskCancelledWebhookData


OutboundWebhookPayload = Annotated[
    TaskStartedWebhookPayload
    | TaskCompletedWebhookPayload
    | TaskFailedWebhookPayload
    | TaskCancelledWebhookPayload,
    Field(discriminator="event_type"),
]


class WebhookBasicAuth(BaseModel):
    username: str
    password: str

    def _to_rest_model(self) -> V1WebhookBasicAuth:
        return V1WebhookBasicAuth(username=self.username, password=self.password)


class WebhookAPIKeyAuth(BaseModel):
    header_name: str
    api_key: str

    def _to_rest_model(self) -> V1WebhookAPIKeyAuth:
        return V1WebhookAPIKeyAuth(headerName=self.header_name, apiKey=self.api_key)


class WebhookHMACAuth(BaseModel):
    algorithm: WebhookHMACAlgorithm
    encoding: WebhookHMACEncoding
    signature_header_name: str
    signing_secret: str

    def _to_rest_model(self) -> V1WebhookHMACAuth:
        return V1WebhookHMACAuth(
            algorithm=V1WebhookHMACAlgorithm(self.algorithm),
            encoding=V1WebhookHMACEncoding(self.encoding),
            signatureHeaderName=self.signature_header_name,
            signingSecret=self.signing_secret,
        )


WebhookAuth = WebhookBasicAuth | WebhookAPIKeyAuth | WebhookHMACAuth


class CreateWebhookRequest(V1CreateWebhookRequestBase):
    auth: V1WebhookBasicAuth | V1WebhookAPIKeyAuth | V1WebhookHMACAuth

    def _to_api_payload(self) -> V1CreateWebhookRequest:
        payload = self.model_dump(by_alias=True, exclude_none=True)
        payload["auth"] = self.auth.model_dump(by_alias=True)
        request_payload: (
            V1CreateWebhookRequestBasicAuth
            | V1CreateWebhookRequestAPIKey
            | V1CreateWebhookRequestHMAC
            | None
        ) = None
        if isinstance(self.auth, V1WebhookBasicAuth):
            payload["authType"] = V1WebhookAuthType.BASIC
            request_payload = V1CreateWebhookRequestBasicAuth.from_dict(payload)
        elif isinstance(self.auth, V1WebhookAPIKeyAuth):
            payload["authType"] = V1WebhookAuthType.API_KEY
            request_payload = V1CreateWebhookRequestAPIKey.from_dict(payload)
        else:
            payload["authType"] = V1WebhookAuthType.HMAC
            request_payload = V1CreateWebhookRequestHMAC.from_dict(payload)
        if request_payload is None:
            raise ValueError("failed to build create webhook request from payload")
        return V1CreateWebhookRequest(request_payload)


def _create_outbound_webhook_request(
    name: str,
    destination_url: str,
    subscriptions: list[OutboundWebhookEventType],
    auth: WebhookAuth,
) -> V1CreateOutboundWebhookRequest:
    events = [V1OutboundWebhookEventType(event) for event in subscriptions]

    if isinstance(auth, WebhookBasicAuth):
        return V1CreateOutboundWebhookRequest(
            V1CreateOutboundWebhookRequestBasicAuth(
                name=name,
                destinationUrl=destination_url,
                subscriptions=events,
                authType="BASIC",
                auth=auth._to_rest_model(),
            )
        )

    if isinstance(auth, WebhookAPIKeyAuth):
        return V1CreateOutboundWebhookRequest(
            V1CreateOutboundWebhookRequestAPIKey(
                name=name,
                destinationUrl=destination_url,
                subscriptions=events,
                authType="API_KEY",
                auth=auth._to_rest_model(),
            )
        )

    return V1CreateOutboundWebhookRequest(
        V1CreateOutboundWebhookRequestHMAC(
            name=name,
            destinationUrl=destination_url,
            subscriptions=events,
            authType="HMAC",
            auth=auth._to_rest_model(),
        )
    )


class WebhooksClient(BaseRestClient):
    """
    The webhooks client provides methods for managing incoming and outbound webhooks in Hatchet.

    Incoming webhooks allow external systems to trigger Hatchet workflows by sending HTTP
    requests to dedicated endpoints. This enables real-time integration with
    third-party services like GitHub, Stripe, Slack, or any system that can send
    webhook events.

    Outbound webhooks send HTTP requests from Hatchet to a URL you choose when tasks
    change state. They are managed with the methods ending in `_outbound`.
    """

    def _wa(self, client: ApiClient) -> WebhookApi:
        from hatchet_sdk.clients.rest.api.webhook_api import WebhookApi

        return WebhookApi(client)

    async def aio_list(
        self,
        *,
        limit: int | None = None,
        offset: int | None = None,
        webhook_names: builtins.list[str] | None = None,
        source_names: builtins.list[WebhookSourceName] | None = None,
    ) -> builtins.list[V1Webhook]:
        """
        List webhooks for a given tenant.

        :param limit: The maximum number of webhooks to return.
        :param offset: The number of webhooks to skip before starting to collect the result set.
        :param webhook_names: A list of webhook names to filter by.
        :param source_names: A list of source names to filter by.

        :return: A list of webhooks matching the specified criteria.
        """
        return await asyncio.to_thread(
            self.list,
            limit=limit,
            offset=offset,
            webhook_names=webhook_names,
            source_names=source_names,
        )

    def list(
        self,
        *,
        limit: int | None = None,
        offset: int | None = None,
        webhook_names: builtins.list[str] | None = None,
        source_names: builtins.list[WebhookSourceName] | None = None,
    ) -> builtins.list[V1Webhook]:
        """
        List webhooks for a given tenant.

        :param limit: The maximum number of webhooks to return.
        :param offset: The number of webhooks to skip before starting to collect the result set.
        :param webhook_names: A list of webhook names to filter by.
        :param source_names: A list of source names to filter by.

        :return: A list of webhooks matching the specified criteria.
        """
        with self.client() as client:
            v1_webhook_list = tenacity_retry(
                self._wa(client).v1_webhook_list, self.client_config.tenacity
            )
            wl = v1_webhook_list(
                tenant=self.tenant_id,
                limit=limit,
                offset=offset,
                webhook_names=webhook_names,
                source_names=(
                    [V1WebhookSourceName(name) for name in source_names]
                    if source_names is not None
                    else None
                ),
            )

            return wl.rows or []

    def get(self, webhook_name: str) -> V1Webhook:
        """
        Get a webhook by its name.

        :param webhook_name: The name of the webhook to retrieve.

        :return: The webhook with the specified name.
        """
        with self.client() as client:
            v1_webhook_get = tenacity_retry(
                self._wa(client).v1_webhook_get, self.client_config.tenacity
            )
            return v1_webhook_get(
                tenant=self.tenant_id,
                v1_webhook=webhook_name,
            )

    async def aio_get(self, webhook_name: str) -> V1Webhook:
        """
        Get a webhook by its name.

        :param webhook_name: The name of the webhook to retrieve.

        :return: The webhook with the specified name.
        """
        return await asyncio.to_thread(self.get, webhook_name)

    def create(
        self,
        source_name: WebhookSourceName,
        name: str,
        *,
        event_key_expression: str,
        auth: WebhookAuth,
        scope_expression: str | None = None,
        static_payload: dict[str, Any] | None = None,
        return_event_as_response_payload: bool = True,
    ) -> V1Webhook:
        """
        Create a new webhook.

        :param source_name: The source name identifying the external system sending webhook events.
        :param name: The name of the webhook.
        :param event_key_expression: A CEL expression used to extract the event key from the incoming payload.
        :param auth: The authentication configuration for the webhook (basic auth, API key, or HMAC).
        :param scope_expression: An optional CEL expression used to extract the scope from the incoming payload.
        :param static_payload: An optional static payload to merge into every triggered event.
        :param return_event_as_response_payload: Whether to return the triggered event as the response payload of the webhook request.

        :return: The created webhook.
        """
        validated_payload = CreateWebhookRequest(
            sourceName=V1WebhookSourceName(source_name),
            name=name,
            eventKeyExpression=event_key_expression,
            scopeExpression=scope_expression,
            staticPayload=static_payload,
            auth=auth._to_rest_model(),
            returnEventAsResponsePayload=return_event_as_response_payload,
        )
        with self.client() as client:
            return self._wa(client).v1_webhook_create(
                tenant=self.tenant_id,
                v1_create_webhook_request=validated_payload._to_api_payload(),
            )

    async def aio_create(
        self,
        source_name: WebhookSourceName,
        name: str,
        *,
        event_key_expression: str,
        auth: WebhookAuth,
        scope_expression: str | None = None,
        static_payload: dict[str, Any] | None = None,
        return_event_as_response_payload: bool = True,
    ) -> V1Webhook:
        """
        Create a new webhook.

        :param source_name: The source name identifying the external system sending webhook events.
        :param name: The name of the webhook.
        :param event_key_expression: A CEL expression used to extract the event key from the incoming payload.
        :param auth: The authentication configuration for the webhook (basic auth, API key, or HMAC).
        :param scope_expression: An optional CEL expression used to extract the scope from the incoming payload.
        :param static_payload: An optional static payload to merge into every triggered event.
        :param return_event_as_response_payload: Whether to return the triggered event as the response payload of the webhook request.

        :return: The created webhook.
        """
        return await asyncio.to_thread(
            self.create,
            source_name,
            name,
            event_key_expression=event_key_expression,
            auth=auth,
            scope_expression=scope_expression,
            static_payload=static_payload,
            return_event_as_response_payload=return_event_as_response_payload,
        )

    def update(
        self,
        webhook_name: str,
        *,
        event_key_expression: str | None = None,
        scope_expression: str | None = None,
        static_payload: dict[str, Any] | None = None,
        return_event_as_response_payload: bool | None = None,
    ) -> V1Webhook:
        """
        Update a webhook by its name.

        :param webhook_name: The name of the webhook to update.
        :param event_key_expression: An updated CEL expression used to extract the event key from the incoming payload.
        :param scope_expression: An updated CEL expression used to extract the scope from the incoming payload.
        :param static_payload: An updated static payload to merge into every triggered event.
        :param return_event_as_response_payload: Whether to return the triggered event as the response payload of the webhook request.

        :return: The updated webhook.
        """
        with self.client() as client:
            return self._wa(client).v1_webhook_update(
                tenant=self.tenant_id,
                v1_webhook=webhook_name,
                v1_update_webhook_request=V1UpdateWebhookRequest(
                    eventKeyExpression=event_key_expression,
                    scopeExpression=scope_expression,
                    staticPayload=static_payload,
                    returnEventAsResponsePayload=return_event_as_response_payload,
                ),
            )

    async def aio_update(
        self,
        webhook_name: str,
        *,
        event_key_expression: str | None = None,
        scope_expression: str | None = None,
        static_payload: dict[str, Any] | None = None,
        return_event_as_response_payload: bool | None = None,
    ) -> V1Webhook:
        """
        Update a webhook by its name.

        :param webhook_name: The name of the webhook to update.
        :param event_key_expression: An updated CEL expression used to extract the event key from the incoming payload.
        :param scope_expression: An updated CEL expression used to extract the scope from the incoming payload.
        :param static_payload: An updated static payload to merge into every triggered event.
        :param return_event_as_response_payload: Whether to return the triggered event as the response payload of the webhook request.

        :return: The updated webhook.
        """
        return await asyncio.to_thread(
            self.update,
            webhook_name,
            event_key_expression=event_key_expression,
            scope_expression=scope_expression,
            static_payload=static_payload,
            return_event_as_response_payload=return_event_as_response_payload,
        )

    def delete(self, webhook_name: str) -> V1Webhook:
        """
        Delete a webhook by its name.

        :param webhook_name: The name of the webhook to delete.

        :return: The deleted webhook.
        """
        with self.client() as client:
            return self._wa(client).v1_webhook_delete(
                tenant=self.tenant_id,
                v1_webhook=webhook_name,
            )

    async def aio_delete(self, webhook_name: str) -> V1Webhook:
        """
        Delete a webhook by its name.

        :param webhook_name: The name of the webhook to delete.

        :return: The deleted webhook.
        """
        return await asyncio.to_thread(self.delete, webhook_name)

    def list_outbound(self) -> builtins.list[V1OutboundWebhook]:
        """
        List all outbound webhooks for the tenant.

        :return: A list of outbound webhooks.
        """
        with self.client() as client:
            v1_outbound_webhook_list = tenacity_retry(
                self._wa(client).v1_outbound_webhook_list, self.client_config.tenacity
            )
            return v1_outbound_webhook_list(tenant=self.tenant_id).rows

    async def aio_list_outbound(self) -> builtins.list[V1OutboundWebhook]:
        """
        List all outbound webhooks for the tenant.

        :return: A list of outbound webhooks.
        """
        return await asyncio.to_thread(self.list_outbound)

    def create_outbound(
        self,
        name: str,
        *,
        destination_url: str,
        subscriptions: builtins.list[OutboundWebhookEventType],
        auth: WebhookAuth,
    ) -> V1OutboundWebhook:
        """
        Create an outbound webhook, which sends a request to a URL when one of the subscribed events happens. If an outbound webhook with this name already exists, it is overwritten.

        :param name: The name of the outbound webhook.
        :param destination_url: The https URL to send requests to.
        :param subscriptions: The events to send requests for.
        :param auth: The credentials to send with each request (basic auth, API key, or HMAC). For HMAC, the signature is computed over the raw request body.

        :return: The created outbound webhook.
        """
        with self.client() as client:
            return self._wa(client).v1_outbound_webhook_create(
                tenant=self.tenant_id,
                v1_create_outbound_webhook_request=_create_outbound_webhook_request(
                    name=name,
                    destination_url=destination_url,
                    subscriptions=subscriptions,
                    auth=auth,
                ),
            )

    async def aio_create_outbound(
        self,
        name: str,
        *,
        destination_url: str,
        subscriptions: builtins.list[OutboundWebhookEventType],
        auth: WebhookAuth,
    ) -> V1OutboundWebhook:
        """
        Create an outbound webhook, which sends a request to a URL when one of the subscribed events happens. If an outbound webhook with this name already exists, it is overwritten.

        :param name: The name of the outbound webhook.
        :param destination_url: The https URL to send requests to.
        :param subscriptions: The events to send requests for.
        :param auth: The credentials to send with each request (basic auth, API key, or HMAC). For HMAC, the signature is computed over the raw request body.

        :return: The created outbound webhook.
        """
        return await asyncio.to_thread(
            self.create_outbound,
            name,
            destination_url=destination_url,
            subscriptions=subscriptions,
            auth=auth,
        )

    def delete_outbound(self, webhook_name: str) -> V1OutboundWebhook:
        """
        Delete an outbound webhook by its name.

        :param webhook_name: The name of the outbound webhook to delete.

        :return: The deleted outbound webhook.
        """
        with self.client() as client:
            return self._wa(client).v1_outbound_webhook_delete(
                tenant=self.tenant_id,
                outbound_webhook=webhook_name,
            )

    async def aio_delete_outbound(self, webhook_name: str) -> V1OutboundWebhook:
        """
        Delete an outbound webhook by its name.

        :param webhook_name: The name of the outbound webhook to delete.

        :return: The deleted outbound webhook.
        """
        return await asyncio.to_thread(self.delete_outbound, webhook_name)
