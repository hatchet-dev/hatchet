package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/hatchet-dev/hatchet/pkg/cmdutils"
	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

// > Key provider
// Hard-coded for the example only. In production, keep these keys in a KMS
// and call it from GenerateDataKey and UnwrapDataKey.
//
// To rotate, add a key here and deploy that everywhere payloads are read, then
// change currentKeyEncryptionKeyID. The old key stays in the mapping,
// because payloads encrypted before the rotation still need it.
var hardCodedKeyEncryptionKeysByID = map[string]string{
	"2026-06": "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f",
	"2026-12": "202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f",
}

const currentKeyEncryptionKeyID = "2026-12"

type HardCodedKeyProvider struct{}

func newKeyEncryptionCipher(keyID string) (cipher.AEAD, error) {
	key, err := hex.DecodeString(hardCodedKeyEncryptionKeysByID[keyID])
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	return cipher.NewGCM(block)
}

func (HardCodedKeyProvider) GenerateDataKey(_ string) (hatchet.DataKey, error) {
	gcm, err := newKeyEncryptionCipher(currentKeyEncryptionKeyID)
	if err != nil {
		return hatchet.DataKey{}, err
	}

	plaintext := make([]byte, 32)
	nonce := make([]byte, gcm.NonceSize())

	if _, err := rand.Read(plaintext); err != nil {
		return hatchet.DataKey{}, err
	}

	if _, err := rand.Read(nonce); err != nil {
		return hatchet.DataKey{}, err
	}

	return hatchet.DataKey{
		KeyID:     currentKeyEncryptionKeyID,
		Plaintext: plaintext,
		Wrapped:   gcm.Seal(nonce, nonce, plaintext, nil),
	}, nil
}

func (HardCodedKeyProvider) UnwrapDataKey(keyID string, wrapped []byte) ([]byte, error) {
	gcm, err := newKeyEncryptionCipher(keyID)
	if err != nil {
		return nil, err
	}

	if len(wrapped) < gcm.NonceSize() {
		return nil, fmt.Errorf("wrapped data key is too short")
	}

	nonce, ciphertext := wrapped[:gcm.NonceSize()], wrapped[gcm.NonceSize():]

	return gcm.Open(nil, nonce, ciphertext, nil)
}

// !!

type EncryptedInput struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

type Summary struct {
	Summary string `json:"summary"`
}

type EncryptedEventWaiterInput struct {
	Scope string `json:"scope"`
}

const EncryptedEventKey = "encryption:summarize"

func main() {
	// > Client
	payloadEncryptor := hatchet.NewPayloadEncryptor(HardCodedKeyProvider{})

	client, err := hatchet.NewClient(hatchet.WithPayloadEncryptor(payloadEncryptor))
	if err != nil {
		log.Fatalf("failed to create hatchet client: %v", err)
	}
	// !!

	// > Encrypted workflow
	encryptedWorkflow := client.NewWorkflow("encrypted-workflow", hatchet.WithEncryptedPayloads())

	summarize := encryptedWorkflow.NewTask("summarize", func(ctx hatchet.Context, input EncryptedInput) (Summary, error) {
		return Summary{Summary: input.Name + ": " + input.Role}, nil
	})

	encryptedWorkflow.NewTask("shout", func(ctx hatchet.Context, input EncryptedInput) (Summary, error) {
		var summary Summary
		if err := ctx.ParentOutput(summarize, &summary); err != nil {
			return Summary{}, err
		}

		return Summary{Summary: strings.ToUpper(summary.Summary)}, nil
	}, hatchet.WithParents(summarize))
	// !!

	encryptedChild := client.NewStandaloneTask("encrypted-child", func(ctx hatchet.Context, input any) (Summary, error) {
		return Summary{Summary: "anna karenina: child"}, nil
	}, hatchet.WithEncryptedPayloads())

	durableParentOfEncryptedChild := client.NewStandaloneDurableTask("durable-parent-of-encrypted-child", func(ctx hatchet.DurableContext, input any) (Summary, error) {
		childResult, err := encryptedChild.Run(ctx, nil)
		if err != nil {
			return Summary{}, err
		}

		var childOutput Summary
		if err := childResult.Into(&childOutput); err != nil {
			return Summary{}, err
		}

		return Summary{Summary: strings.ToUpper(childOutput.Summary)}, nil
	}, hatchet.WithEncryptedPayloads())

	waitForEncryptedEvent := client.NewStandaloneDurableTask("wait-for-encrypted-event", func(ctx hatchet.DurableContext, input EncryptedEventWaiterInput) (Summary, error) {
		now, err := ctx.Now()
		if err != nil {
			return Summary{}, err
		}

		event, err := ctx.WaitForEvent(EncryptedEventKey, "",
			hatchet.WithEventScope(input.Scope),
			hatchet.WithConsiderEventsSince(now.Add(-time.Minute)),
		)
		if err != nil {
			return Summary{}, err
		}

		var payload EncryptedInput
		if err := hatchet.EventInto(event, &payload); err != nil {
			return Summary{}, err
		}

		return Summary{Summary: payload.Name + ": " + payload.Role}, nil
	}, hatchet.WithEncryptedPayloads())

	worker, err := client.NewWorker("encryption-worker",
		hatchet.WithWorkflows(encryptedWorkflow, encryptedChild, durableParentOfEncryptedChild, waitForEncryptedEvent),
	)
	if err != nil {
		log.Fatalf("failed to create worker: %v", err)
	}

	interruptCtx, cancel := cmdutils.NewInterruptContext()
	defer cancel()

	go func() {
		if err := worker.StartBlocking(interruptCtx); err != nil {
			log.Fatalf("failed to start worker: %v", err)
		}
	}()

	trigger := func(ctx context.Context) error {
		// > Trigger an encrypted workflow
		result, err := encryptedWorkflow.Run(ctx, EncryptedInput{Name: "Anna Karenina", Role: "protagonist"})
		if err != nil {
			return err
		}

		var shouted Summary
		if err := result.TaskOutput("shout").Into(&shouted); err != nil {
			return err
		}

		fmt.Println(shouted.Summary)
		// !!

		// > Push an encrypted event
		err = client.Events().Push(ctx, EncryptedEventKey,
			EncryptedInput{Name: "Anna Karenina", Role: "protagonist"},
			hatchet.WithEncryptedEventPayload(),
		)
		// !!

		return err
	}

	if err := trigger(interruptCtx); err != nil {
		log.Printf("failed to trigger: %v", err)
	}

	<-interruptCtx.Done()
}
