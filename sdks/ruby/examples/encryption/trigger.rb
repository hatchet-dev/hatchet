# frozen_string_literal: true

require_relative "worker"

# > Trigger an encrypted workflow
result = ENCRYPTED_WORKFLOW.run({ "name" => "Anna Karenina", "role" => "protagonist" })

puts result["shout"]
# !!

# > Push an encrypted event
HATCHET_WITH_ENCRYPTION.events.push(
  ENCRYPTED_EVENT_KEY,
  { "name" => "Anna Karenina", "role" => "protagonist" },
  encrypt_payload: true,
)
# !!
