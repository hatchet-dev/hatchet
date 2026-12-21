# frozen_string_literal: true

require "spec_helper"

RSpec.describe Hatchet::PayloadEncryptor do
  let(:xor_key_provider_class) do
    Class.new(Hatchet::KeyProvider) do
      def initialize(wrapping_keys_by_id, current_key_id = nil)
        super()
        @wrapping_keys_by_id = wrapping_keys_by_id
        @current_key_id = current_key_id
      end

      def get_key_name(input)
        @current_key_id || input["customer_id"]
      end

      def generate_data_key(key_name)
        plaintext = (0...32).to_a.pack("C*")

        Hatchet::DataKey.new(key_id: key_name, plaintext: plaintext, wrapped: xor(plaintext, key_name))
      end

      def unwrap_data_key(key_id, wrapped)
        xor(wrapped, key_id)
      end

      private

      def xor(data, key_id)
        data.bytes.map { |byte| byte ^ @wrapping_keys_by_id.fetch(key_id) }.pack("C*")
      end
    end
  end

  it "decrypts a payload encrypted before a wrapping key rotation after it" do
    wrapping_keys_by_id = { "old" => 0x11, "new" => 0x22 }

    stored_before_rotation = described_class.new(xor_key_provider_class.new(wrapping_keys_by_id, "old"))
      .encrypt_input('{"summary": "before"}')

    encryptor_after_rotation = described_class.new(xor_key_provider_class.new(wrapping_keys_by_id, "new"))
    stored_after_rotation = encryptor_after_rotation.encrypt_input('{"summary": "after"}')

    expect(stored_after_rotation["__hatchet_encrypted_payload"]["kid"]).to eq("new")
    expect(described_class.decrypt_payload_if_encrypted(stored_before_rotation, encryptor_after_rotation))
      .to eq({ "summary" => "before" })
    expect(described_class.decrypt_payload_if_encrypted(stored_after_rotation, encryptor_after_rotation))
      .to eq({ "summary" => "after" })
  end

  it "stops only the revoked customer's payloads at the max age" do
    seconds_since_start = 0
    allow(Process).to receive(:clock_gettime).and_call_original
    allow(Process).to receive(:clock_gettime).with(Process::CLOCK_MONOTONIC) { 1000.0 + seconds_since_start }

    wrapping_keys_by_id = { "revoked" => 0x11, "active" => 0x22 }
    encryptor = described_class.new(
      xor_key_provider_class.new(wrapping_keys_by_id),
      data_key_refresh_interval_seconds: 3600,
      data_key_max_age_seconds: 7200,
      logger: Logger.new(File::NULL),
    )
    revoked_input = '{"customer_id": "revoked"}'
    stored = encryptor.encrypt_input(revoked_input)
    described_class.decrypt_payload_if_encrypted(stored, encryptor)

    wrapping_keys_by_id.delete("revoked")

    seconds_since_start = 5400
    encryptor.encrypt_input(revoked_input)
    expect(described_class.decrypt_payload_if_encrypted(stored, encryptor)).to eq({ "customer_id" => "revoked" })

    seconds_since_start = 7200
    expect { encryptor.encrypt_input(revoked_input) }.to raise_error(KeyError)
    expect { described_class.decrypt_payload_if_encrypted(stored, encryptor) }.to raise_error(KeyError)

    stored_for_active_customer = encryptor.encrypt_input('{"customer_id": "active"}')
    expect(stored_for_active_customer["__hatchet_encrypted_payload"]["kid"]).to eq("active")
  end

  it "decrypts a payload encrypted by the Python SDK" do
    encrypted_by_python_sdk = {
      "__hatchet_encrypted_payload" => {
        "v" => 1,
        "alg" => "AES-256-GCM",
        "kid" => "old",
        "wrapped_dek" => "ERATEhUUFxYZGBsaHRwfHgEAAwIFBAcGCQgLCg0MDw4=",
        "nonce" => "xfb+N4qqHJ0koqgj",
        "ct" => "ThhKX8xNytNIQtwt4qmowO5FSB5g6obPhlcKhQgyM0gPGUPSCQ==",
      },
    }

    encryptor = described_class.new(xor_key_provider_class.new({ "old" => 0x11 }, "old"))

    expect(described_class.decrypt_payload_if_encrypted(encrypted_by_python_sdk, encryptor)).to eq({ "summary" => "before" })
  end
end
