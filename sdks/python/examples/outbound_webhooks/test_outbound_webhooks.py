import asyncio
import hashlib
import hmac
from collections.abc import AsyncGenerator, Awaitable, Callable
from contextlib import asynccontextmanager
from uuid import uuid4

import pytest
from aiohttp import BasicAuth, web
from pydantic import TypeAdapter

from examples.idempotency.worker import (
    IdempotencyInput,
    idempotent_status_based_task,
)
from examples.return_exceptions.worker import Input, return_exceptions_task
from examples.simple.worker import simple
from hatchet_sdk import (
    CancelledRunError,
    FailedTaskRunExceptionGroup,
    Hatchet,
    OutboundWebhookEventType,
    OutboundWebhookPayload,
    TaskCancelledWebhookPayload,
    TaskCompletedWebhookPayload,
    TaskFailedWebhookPayload,
    TaskStartedWebhookPayload,
    WebhookAPIKeyAuth,
    WebhookBasicAuth,
    WebhookHMACAuth,
)
from hatchet_sdk.features.webhooks import WebhookAuth

FinishedPayload = (
    TaskCompletedWebhookPayload | TaskFailedWebhookPayload | TaskCancelledWebhookPayload
)

payload_adapter: TypeAdapter[OutboundWebhookPayload] = TypeAdapter(
    OutboundWebhookPayload
)


BASIC_AUTH = WebhookBasicAuth(username="user", password="password")
API_KEY_AUTH = WebhookAPIKeyAuth(header_name="X-API-Key", api_key="api-key")
HMAC_AUTH = WebhookHMACAuth(
    algorithm="SHA256",
    encoding="HEX",
    signature_header_name="X-Signature",
    signing_secret="signing-secret",
)


def expected_auth_header(auth: WebhookAuth, body: bytes) -> tuple[str, str]:
    if isinstance(auth, WebhookBasicAuth):
        return "Authorization", BasicAuth(auth.username, auth.password).encode()

    if isinstance(auth, WebhookAPIKeyAuth):
        return auth.header_name, auth.api_key

    signature = hmac.new(auth.signing_secret.encode(), body, hashlib.sha256)

    return auth.signature_header_name, signature.hexdigest()


@asynccontextmanager
async def webhook_receiver(
    auth: WebhookAuth, auth_matches: list[bool]
) -> AsyncGenerator[tuple[str, asyncio.Queue[OutboundWebhookPayload]], None]:
    received: asyncio.Queue[OutboundWebhookPayload] = asyncio.Queue()

    async def handle(request: web.Request) -> web.Response:
        body = await request.read()
        header_name, expected = expected_auth_header(auth, body)
        auth_matches.append(request.headers.get(header_name) == expected)
        await received.put(payload_adapter.validate_json(body))
        return web.Response()

    app = web.Application()
    app.router.add_post("/", handle)
    runner = web.AppRunner(app)
    await runner.setup()

    try:
        await web.TCPSite(runner, "127.0.0.1", 0).start()
        port = runner.addresses[0][1]
        yield f"http://127.0.0.1:{port}/", received
    finally:
        await runner.cleanup()


async def run_completing_task() -> str:
    ref = await simple.aio_run(wait_for_result=False)
    await ref.aio_result()

    return ref.workflow_run_id


async def run_failing_task() -> str:
    ref = await return_exceptions_task.aio_run(Input(index=0), wait_for_result=False)

    with pytest.raises(FailedTaskRunExceptionGroup):
        await ref.aio_result()

    return ref.workflow_run_id


async def run_cancelled_task() -> str:
    ref = await idempotent_status_based_task.aio_run(
        IdempotencyInput(id=str(uuid4()), desired_status="cancel"),
        wait_for_result=False,
    )

    with pytest.raises(CancelledRunError):
        await ref.aio_result()

    return ref.workflow_run_id


async def receive_started_and_finished(
    received: asyncio.Queue[OutboundWebhookPayload], task_id: str
) -> tuple[TaskStartedWebhookPayload, FinishedPayload]:
    started: TaskStartedWebhookPayload | None = None
    finished: FinishedPayload | None = None

    while started is None or finished is None:
        payload = await received.get()

        if payload.data.task_id != task_id:
            continue

        if payload.event_type == "task-started":
            started = payload
        else:
            finished = payload

    return started, finished


async def run_until_events_received(
    run_task: Callable[[], Awaitable[str]],
    received: asyncio.Queue[OutboundWebhookPayload],
) -> tuple[TaskStartedWebhookPayload, FinishedPayload]:
    # The engine caches each tenant's webhooks for a few seconds, so the first
    # runs can finish before it knows about a webhook that was just created.
    while True:
        task_id = await run_task()

        try:
            return await asyncio.wait_for(
                receive_started_and_finished(received, task_id), timeout=1
            )
        except TimeoutError:
            continue


@pytest.mark.parametrize(
    ("run_task", "finished_event_type", "auth"),
    [
        (run_completing_task, "task-completed", BASIC_AUTH),
        (run_failing_task, "task-failed", API_KEY_AUTH),
        (run_cancelled_task, "task-cancelled", HMAC_AUTH),
    ],
)
@pytest.mark.asyncio(loop_scope="session")
async def test_outbound_webhook_create_send(
    hatchet: Hatchet,
    run_task: Callable[[], Awaitable[str]],
    finished_event_type: OutboundWebhookEventType,
    auth: WebhookAuth,
) -> None:
    name = f"test-outbound-{uuid4()}"
    auth_matches: list[bool] = []

    async with webhook_receiver(auth, auth_matches) as (url, received):
        await hatchet.webhooks.aio_create_outbound(
            name,
            destination_url=url,
            subscriptions=["task-started", finished_event_type],
            auth=auth,
        )

        try:
            started, finished = await asyncio.wait_for(
                run_until_events_received(run_task, received), timeout=20
            )
        finally:
            await hatchet.webhooks.aio_delete_outbound(name)

    assert all(auth_matches)
    assert finished.event_type == finished_event_type
    assert started.data.workflow_id == finished.data.workflow_id
    assert started.data.retry_count == finished.data.retry_count == 0
    assert started.data.acked_at.year > 1
