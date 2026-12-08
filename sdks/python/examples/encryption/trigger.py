from examples.encryption.worker import EncryptedInput, encrypted_workflow, shout

# > Trigger an encrypted workflow
result = encrypted_workflow.run(
    EncryptedInput(name="Anna Karenina", role="protagonist")
)

## the client decrypts outputs on the way back
print(result[shout.name])
# !!
