# frozen_string_literal: true

require "hatchet-sdk"
require_relative "../simple/worker"

# > Create an outbound webhook
HATCHET.webhooks.create_outbound(
  name: "notify-on-finish",
  workflow_id: SIMPLE.id,
  destination_url: "https://example.com/hatchet-webhooks",
  subscriptions: ["task-completed", "task-failed"],
  signing_secret: ENV.fetch("HATCHET_OUTBOUND_WEBHOOK_SECRET")
)
# !!
