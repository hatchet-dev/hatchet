# frozen_string_literal: true

# Requires the `aws-sdk-kms` gem, which the examples Gemfile does not include.
require "aws-sdk-kms"
require "hatchet-sdk"

# > AWS KMS key provider
class AwsKmsKeyProvider < Hatchet::KeyProvider
  def initialize(key_id:)
    super()
    @key_id = key_id

    # The SDK calls the key provider synchronously, so fail fast instead of
    # blocking the worker for the AWS SDK's default 60 second timeouts.
    @kms = Aws::KMS::Client.new(
      http_open_timeout: 2,
      http_read_timeout: 2,
      retry_mode: "standard",
      max_attempts: 2,
    )
  end

  def generate_data_key(_key_name)
    response = @kms.generate_data_key(key_id: @key_id, key_spec: "AES_256")

    # The response's `key_id` is the ARN of the KMS key that wrapped the data key,
    # even if `@key_id` is an alias.
    Hatchet::DataKey.new(
      key_id: response.key_id,
      plaintext: response.plaintext,
      wrapped: response.ciphertext_blob,
    )
  end

  def unwrap_data_key(key_id, wrapped)
    @kms.decrypt(key_id: key_id, ciphertext_blob: wrapped).plaintext
  end
end
# !!

# > Client with AWS KMS
HATCHET_WITH_AWS_KMS_ENCRYPTION = Hatchet::Client.new(
  payload_encryptor: Hatchet::PayloadEncryptor.new(
    AwsKmsKeyProvider.new(key_id: ENV.fetch("HATCHET_PAYLOAD_KMS_KEY_ID")),
  ),
)
# !!
