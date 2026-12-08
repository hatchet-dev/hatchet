from examples.encryption.worker import EncryptedInput, encrypted_workflow, shout

# > Trigger an encrypted workflow
result = encrypted_workflow.run(
    EncryptedInput(name="Anna Karenina", role="protagonist")
)

print(result[shout.name])
# !!
