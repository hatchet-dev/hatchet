import asyncio
from collections.abc import AsyncGenerator
from contextlib import asynccontextmanager

import pytest
from aiohttp import web
from pydantic import TypeAdapter

from examples.simple.worker import simple
from hatchet_sdk import (
    Hatchet,
    OutboundWebhookPayload,
    TaskCompletedWebhookData,
    TaskStartedWebhookData,
)

payload_adapter: TypeAdapter[OutboundWebhookPayload] = TypeAdapter(
    OutboundWebhookPayload
)


@asynccontextmanager
async def webhook_receiver() -> (
    AsyncGenerator[tuple[str, asyncio.Queue[OutboundWebhookPayload]], None]
):
    received: asyncio.Queue[OutboundWebhookPayload] = asyncio.Queue()

    async def handle(request: web.Request) -> web.Response:
        await received.put(payload_adapter.validate_json(await request.read()))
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


async def receive_started_and_completed(
    received: asyncio.Queue[OutboundWebhookPayload], task_id: str
) -> tuple[TaskStartedWebhookData, TaskCompletedWebhookData]:
    started: TaskStartedWebhookData | None = None
    completed: TaskCompletedWebhookData | None = None

    while started is None or completed is None:
        payload = await received.get()

        if payload.data.task_id != task_id:
            continue

        if payload.event_type == "task-started":
            started = payload.data
        else:
            completed = payload.data

    return started, completed


async def run_simple_until_events_received(
    received: asyncio.Queue[OutboundWebhookPayload],
) -> tuple[TaskStartedWebhookData, TaskCompletedWebhookData]:
    # The engine caches each tenant's webhooks for a few seconds, so the first
    # runs can finish before it knows about a webhook that was just created.
    while True:
        ref = await simple.aio_run(wait_for_result=False)
        await ref.aio_result()

        try:
            return await asyncio.wait_for(
                receive_started_and_completed(received, ref.workflow_run_id),
                timeout=1,
            )
        except TimeoutError:
            continue


@pytest.mark.asyncio(loop_scope="session")
async def test_outbound_webhook_create_send(hatchet: Hatchet, test_run_id: str) -> None:
    name = f"test-outbound-{test_run_id}"

    async with webhook_receiver() as (url, received):
        await hatchet.webhooks.aio_create_outbound(
            name, destination_url=url, subscriptions=["task-completed", "task-started"]
        )

        try:
            started, completed = await asyncio.wait_for(
                run_simple_until_events_received(received), timeout=20
            )
        finally:
            await hatchet.webhooks.aio_delete_outbound(name)

    assert started.workflow_id == completed.workflow_id
    assert started.retry_count == completed.retry_count == 0
    assert started.acked_at.year > 1
