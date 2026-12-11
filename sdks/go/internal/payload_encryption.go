package internal

import (
	"encoding/json"
	"fmt"

	"github.com/hatchet-dev/hatchet/pkg/worker"
	"github.com/hatchet-dev/hatchet/sdks/go/internal/encryption"
)

func (w *workflowDeclarationImpl[I, O]) decodeWorkflowInput(ctx worker.HatchetContext, input *I) error {
	if w.payloadEncryptor == nil {
		if err := ctx.WorkflowInput(input); err != nil {
			return err
		}

		_, err := encryption.DecryptPayloadIfEncrypted(any(*input), nil)

		return err
	}

	var rawInput any
	if err := ctx.WorkflowInput(&rawInput); err != nil {
		return err
	}

	w.warnIfInputIsPlainText(rawInput)

	return encryption.DecodePayloadInto(rawInput, input, w.payloadEncryptor, true)
}

func (w *workflowDeclarationImpl[I, O]) decodeBatchInput(ctx worker.HatchetContext, input *I) error {
	var rawInputsByMemberID map[string]any
	if err := ctx.BatchInputInto(&rawInputsByMemberID); err != nil {
		return err
	}

	inputsByMemberID := make(map[string]any, len(rawInputsByMemberID))
	anyInputIsEncrypted := false

	for memberID, rawInput := range rawInputsByMemberID {
		w.warnIfInputIsPlainText(rawInput)

		anyInputIsEncrypted = anyInputIsEncrypted || encryption.IsEncryptedPayload(rawInput)

		decryptedInput, err := encryption.DecryptPayloadIfEncrypted(rawInput, w.payloadEncryptor)
		if err != nil {
			return err
		}

		inputsByMemberID[memberID] = decryptedInput
	}

	return encryption.DecodePayloadInto(inputsByMemberID, input, nil, w.payloadEncryptor != nil || anyInputIsEncrypted)
}

func (w *workflowDeclarationImpl[I, O]) warnIfInputIsPlainText(rawInput any) {
	if w.payloadEncryptor == nil || encryption.IsEncryptedPayload(rawInput) {
		return
	}

	if inputObject, ok := rawInput.(map[string]any); !ok || len(inputObject) == 0 {
		return
	}

	w.v0.Logger().Warn().Msgf(
		"`%s` sets WithEncryptedPayloads, but this run's input was sent in plain text. "+
			"Only inputs sent through a workflow or standalone task declared with WithEncryptedPayloads are encrypted.",
		w.name,
	)
}

func (w *workflowDeclarationImpl[I, O]) decodeTaskPayload(payload any, target any) error {
	return encryption.DecodePayloadInto(payload, target, w.payloadEncryptor, w.payloadEncryptor != nil)
}

func (w *workflowDeclarationImpl[I, O]) encryptTaskOutput(output any) (any, error) {
	if w.payloadEncryptor == nil {
		return output, nil
	}

	serializedOutput, err := json.Marshal(output)
	if err != nil {
		// A custom MarshalJSON's error can quote the value it failed on, and the worker
		// sends the message of this error to the engine in plain text.
		return nil, fmt.Errorf("failed to serialize task output: %T. The message is omitted because the payload is encrypted", err)
	}

	if string(serializedOutput) == "null" {
		return output, nil
	}

	encryptedOutput, err := w.payloadEncryptor.Encrypt(serializedOutput)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt task output: %w", err)
	}

	return encryptedOutput, nil
}

func (w *workflowDeclarationImpl[I, O]) encryptBatchTaskOutputs(outputs any) (any, error) {
	outputsByMemberID, ok := outputs.(map[string]any)
	if w.payloadEncryptor == nil || !ok {
		return outputs, nil
	}

	encryptedOutputsByMemberID := make(map[string]any, len(outputsByMemberID))

	for memberID, output := range outputsByMemberID {
		encryptedOutput, err := w.encryptTaskOutput(output)
		if err != nil {
			return nil, err
		}

		encryptedOutputsByMemberID[memberID] = encryptedOutput
	}

	return encryptedOutputsByMemberID, nil
}
