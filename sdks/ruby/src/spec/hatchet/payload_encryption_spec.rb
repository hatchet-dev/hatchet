# frozen_string_literal: true

require "spec_helper"

RSpec.describe Hatchet::PayloadEncryptor do
  let(:xor_key_provider_class) do
    Class.new(Hatchet::KeyProvider) do
      def initialize(wrapping_keys_by_id, current_key_id)
        super()
        @wrapping_keys_by_id = wrapping_keys_by_id
        @current_key_id = current_key_id
      end

      def generate_data_key
        plaintext = (0...32).to_a.pack("C*")

        Hatchet::DataKey.new(key_id: @current_key_id, plaintext: plaintext, wrapped: xor(plaintext, @current_key_id))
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
      .encrypt('{"summary": "before"}')

    encryptor_after_rotation = described_class.new(xor_key_provider_class.new(wrapping_keys_by_id, "new"))
    stored_after_rotation = encryptor_after_rotation.encrypt('{"summary": "after"}')

    expect(stored_after_rotation["__hatchet_encrypted_payload"]["kid"]).to eq("new")
    expect(described_class.decrypt_payload_if_encrypted(stored_before_rotation, encryptor_after_rotation))
      .to eq({ "summary" => "before" })
    expect(described_class.decrypt_payload_if_encrypted(stored_after_rotation, encryptor_after_rotation))
      .to eq({ "summary" => "after" })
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
