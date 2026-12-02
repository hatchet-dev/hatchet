from examples.encryption.worker import PatientInput, encrypted_workflow

# > Trigger an encrypted workflow
result = encrypted_workflow.run(
    PatientInput(patient_name="Ada Lovelace", diagnosis="chronic curiosity")
)

## the client decrypts outputs on the way back
print(result["shout"])
# !!
