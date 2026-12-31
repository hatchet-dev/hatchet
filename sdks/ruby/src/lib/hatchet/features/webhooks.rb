# frozen_string_literal: true

module Hatchet
  module Features
    # Webhooks client for managing outbound webhooks
    #
    # Outbound webhooks send HTTP requests from Hatchet to a URL you choose when
    # tasks change state.
    #
    # @example Creating an outbound webhook
    #   hatchet.webhooks.create_outbound(
    #     name: "notify-on-finish",
    #     workflow_id: my_task.id,
    #     destination_url: "https://example.com/hatchet-webhooks",
    #     subscriptions: ["task-completed", "task-failed"],
    #     signing_secret: ENV.fetch("HATCHET_OUTBOUND_WEBHOOK_SECRET")
    #   )
    #
    # @since 0.16.0
    class Webhooks
      # Initializes a new Webhooks client instance
      #
      # @param rest_client [Object] The configured REST client for API communication
      # @param config [Hatchet::Config] The Hatchet configuration containing tenant_id and other settings
      # @return [void]
      # @since 0.16.0
      def initialize(rest_client, config)
        @rest_client = rest_client
        @config = config
        @webhook_api = HatchetSdkRest::WebhookApi.new(rest_client)
      end

      # List all outbound webhooks for the current tenant
      #
      # @return [Object] The list of outbound webhooks, in its +rows+
      # @raise [HatchetSdkRest::ApiError] If the API request fails
      # @example
      #   hatchet.webhooks.list_outbound.rows.each { |webhook| puts webhook.name }
      def list_outbound
        @webhook_api.v1_outbound_webhook_list(@config.tenant_id)
      end

      # Create an outbound webhook, which sends a request to a URL when one of the subscribed
      # events happens to a task in the workflow. If an outbound webhook with this name already
      # exists, it is overwritten.
      #
      # @param name [String] The name of the outbound webhook
      # @param workflow_id [String] The ID of the workflow whose task events are sent
      # @param destination_url [String] The https URL to send requests to
      # @param subscriptions [Array<String>] The events to send, any of "task-started", "task-completed", "task-failed", and "task-cancelled"
      # @param signing_secret [String] The secret used to sign requests, at least 32 characters long
      # @return [Object] The created outbound webhook
      # @raise [ArgumentError] If an argument is invalid, such as a signing secret that is too short
      # @raise [HatchetSdkRest::ApiError] If the API request fails
      def create_outbound(name:, workflow_id:, destination_url:, subscriptions:, signing_secret:)
        request = HatchetSdkRest::V1CreateOutboundWebhookRequest.new(
          name: name,
          workflow_id: workflow_id,
          destination_url: destination_url,
          subscriptions: subscriptions,
          signing_secret: signing_secret,
        )
        @webhook_api.v1_outbound_webhook_create(@config.tenant_id, request)
      end

      # Delete an outbound webhook by its name
      #
      # @param webhook_name [String] The name of the outbound webhook to delete
      # @return [Object] The deleted outbound webhook
      # @raise [HatchetSdkRest::ApiError] If the API request fails
      # @example
      #   hatchet.webhooks.delete_outbound("notify-on-finish")
      def delete_outbound(webhook_name)
        @webhook_api.v1_outbound_webhook_delete(@config.tenant_id, webhook_name)
      end
    end
  end
end
