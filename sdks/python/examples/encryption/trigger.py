from examples.encryption.worker import (
    ENCRYPTED_EVENT_KEY,
    EncryptedInput,
    encrypted_workflow,
    hatchet,
    shout,
)

# > Trigger an encrypted workflow
result = encrypted_workflow.run(
    EncryptedInput(name="Anna Karenina", role="protagonist")
)

print(result[shout.name])
# !!

# > Push an encrypted event
hatchet.events.push(
    ENCRYPTED_EVENT_KEY,
    EncryptedInput(name="Anna Karenina", role="protagonist").model_dump(),
    encrypt_payload=True,
)
# !!
