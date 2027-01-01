import hashlib
import hmac

from hatchet_sdk import outbound_webhook_payload_adapter


# > Verify the signature
def is_from_hatchet(
    raw_body: bytes, signature_header: str, signing_secret: str
) -> bool:
    expected = hmac.new(signing_secret.encode(), raw_body, hashlib.sha256).hexdigest()

    return hmac.compare_digest(expected, signature_header)


# !!


# > Parse the payload
def handle_outbound_webhook(raw_body: bytes) -> None:
    payload = outbound_webhook_payload_adapter.validate_json(raw_body)

    if payload.event_type == "task-failed":
        print(payload.data.task_external_id, payload.data.reason)


# !!
