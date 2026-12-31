# frozen_string_literal: true

require "json"
require "openssl"

# > Verify the signature
def from_hatchet?(raw_body, signature_header, signing_secret)
  expected = OpenSSL::HMAC.hexdigest("SHA256", signing_secret, raw_body)

  OpenSSL.secure_compare(expected, signature_header)
end
# !!

# > Parse the payload
def handle_outbound_webhook(raw_body)
  payload = JSON.parse(raw_body)

  return unless payload["event_type"] == "task-failed"

  puts "#{payload["data"]["task_external_id"]} #{payload["data"]["reason"]}"
end
# !!
