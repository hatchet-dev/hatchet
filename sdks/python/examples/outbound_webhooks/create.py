import os

from examples.simple.worker import simple
from hatchet_sdk import Hatchet

hatchet = Hatchet()


async def create_outbound_webhook() -> None:
    # > Create an outbound webhook
    workflow_id = await simple.aio_get_id()

    await hatchet.webhooks.aio_create_outbound(
        "notify-on-finish",
        workflow_id=workflow_id,
        destination_url="https://example.com/hatchet-webhooks",
        subscriptions=["task-completed", "task-failed"],
        signing_secret=os.environ["HATCHET_OUTBOUND_WEBHOOK_SECRET"],
    )
    # !!
