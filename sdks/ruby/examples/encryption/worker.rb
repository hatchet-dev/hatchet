# frozen_string_literal: true

# > Key provider
require "hatchet-sdk"
require "openssl"

# Hard-coded for the example only. In production, keep these keys in a KMS
# and call it from `generate_data_key` and `unwrap_data_key`.
#
# To rotate, add a key here and deploy that everywhere payloads are read, then
# change `CURRENT_KEY_ENCRYPTION_KEY_ID`. The old key stays in the mapping,
# because payloads encrypted before the rotation still need it.
HARD_CODED_KEY_ENCRYPTION_KEYS_BY_ID = {
  "2026-06" => ["000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"].pack("H*"),
  "2026-12" => ["202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f"].pack("H*"),
}.freeze
CURRENT_KEY_ENCRYPTION_KEY_ID = "2026-12"
NONCE_LENGTH_BYTES = 12
AUTH_TAG_LENGTH_BYTES = 16

class HardCodedKeyProvider < Hatchet::KeyProvider
  def generate_data_key(_key_name)
    plaintext = OpenSSL::Random.random_bytes(32)
    nonce = OpenSSL::Random.random_bytes(NONCE_LENGTH_BYTES)

    cipher = OpenSSL::Cipher.new("aes-256-gcm").encrypt
    cipher.key = HARD_CODED_KEY_ENCRYPTION_KEYS_BY_ID.fetch(CURRENT_KEY_ENCRYPTION_KEY_ID)
    cipher.iv = nonce
    wrapped = nonce + cipher.update(plaintext) + cipher.final + cipher.auth_tag

    Hatchet::DataKey.new(key_id: CURRENT_KEY_ENCRYPTION_KEY_ID, plaintext: plaintext, wrapped: wrapped)
  end

  def unwrap_data_key(key_id, wrapped)
    ciphertext_length = wrapped.bytesize - NONCE_LENGTH_BYTES - AUTH_TAG_LENGTH_BYTES

    cipher = OpenSSL::Cipher.new("aes-256-gcm").decrypt
    cipher.key = HARD_CODED_KEY_ENCRYPTION_KEYS_BY_ID.fetch(key_id)
    cipher.iv = wrapped.byteslice(0, NONCE_LENGTH_BYTES)
    cipher.auth_tag = wrapped.byteslice(NONCE_LENGTH_BYTES + ciphertext_length, AUTH_TAG_LENGTH_BYTES)
    cipher.update(wrapped.byteslice(NONCE_LENGTH_BYTES, ciphertext_length)) + cipher.final
  end
end
# !!

# > Client
PAYLOAD_ENCRYPTOR = Hatchet::PayloadEncryptor.new(HardCodedKeyProvider.new)

HATCHET_WITH_ENCRYPTION = Hatchet::Client.new(payload_encryptor: PAYLOAD_ENCRYPTOR)
# !!

# > Encrypted workflow
ENCRYPTED_WORKFLOW = HATCHET_WITH_ENCRYPTION.workflow(name: "encrypted-workflow", encrypt_payloads: true)

SUMMARIZE = ENCRYPTED_WORKFLOW.task(:summarize) do |input, _ctx|
  { "summary" => "#{input["name"]}: #{input["role"]}" }
end

SHOUT = ENCRYPTED_WORKFLOW.task(:shout, parents: [SUMMARIZE]) do |_input, ctx|
  { "summary" => ctx.task_output(SUMMARIZE)["summary"].upcase }
end
# !!

ENCRYPTED_CHILD = HATCHET_WITH_ENCRYPTION.task(name: "encrypted-child", encrypt_payloads: true) do |_input, _ctx|
  { "summary" => "anna karenina: child" }
end

DURABLE_PARENT_OF_ENCRYPTED_CHILD = HATCHET_WITH_ENCRYPTION.durable_task(
  name: "durable-parent-of-encrypted-child",
  encrypt_payloads: true,
) do |_input, _ctx|
  child_output = ENCRYPTED_CHILD.run

  { "summary" => child_output["summary"].upcase }
end

ENCRYPTED_EVENT_KEY = "encryption:summarize"

WAIT_FOR_ENCRYPTED_EVENT = HATCHET_WITH_ENCRYPTION.durable_task(
  name: "wait-for-encrypted-event",
  encrypt_payloads: true,
) do |_input, ctx|
  wait_result = ctx.wait_for("event", Hatchet::UserEventCondition.new(event_key: ENCRYPTED_EVENT_KEY))
  event_payload = wait_result["CREATE"].values.first.first

  { "summary" => "#{event_payload["name"]}: #{event_payload["role"]}" }
end

def main
  worker = HATCHET_WITH_ENCRYPTION.worker(
    "encryption-worker",
    workflows: [ENCRYPTED_WORKFLOW, ENCRYPTED_CHILD, DURABLE_PARENT_OF_ENCRYPTED_CHILD, WAIT_FOR_ENCRYPTED_EVENT],
  )
  worker.start
end

main if __FILE__ == $PROGRAM_NAME
