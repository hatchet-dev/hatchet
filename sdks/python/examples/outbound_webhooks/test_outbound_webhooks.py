import asyncio
from collections.abc import AsyncGenerator
from contextlib import asynccontextmanager
from typing import Any

import pytest
from aiohttp import web

from examples.simple.worker import simple
from hatchet_sdk import Hatchet


@asynccontextmanager
async def webhook_receiver() -> (
    AsyncGenerator[tuple[str, asyncio.Queue[dict[str, Any]]], None]
):
    received: asyncio.Queue[dict[str, Any]] = asyncio.Queue()

    async def handle(request: web.Request) -> web.Response:
        await received.put(await request.json())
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


async def run_simple_until_request_received(
    received: asyncio.Queue[dict[str, Any]],
) -> dict[str, Any]:
    # The engine caches each tenant's webhooks for a few seconds, so the first
    # runs can finish before it knows about a webhook that was just created.
    while True:
        await simple.aio_run()
        try:
            return await asyncio.wait_for(received.get(), timeout=1)
        except TimeoutError:
            continue


@pytest.mark.asyncio
async def test_outbound_webhook_create_send(hatchet: Hatchet, test_run_id: str) -> None:
    name = f"test-outbound-{test_run_id}"

    async with webhook_receiver() as (url, received):
        await hatchet.webhooks.aio_create_outbound(
            name, destination_url=url, subscriptions=["task-completed"]
        )

        try:
            payload = await asyncio.wait_for(
                run_simple_until_request_received(received), timeout=20
            )
        finally:
            await hatchet.webhooks.aio_delete_outbound(name)

    assert payload == {"task": "completed"}
