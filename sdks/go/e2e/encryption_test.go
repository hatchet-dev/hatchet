//go:build e2e

package e2e

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	legacyclient "github.com/hatchet-dev/hatchet/pkg/client"
	"github.com/hatchet-dev/hatchet/pkg/client/rest"
	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

const (
	encryptionPlaintext = "anna karenina"
	encryptedEventKey   = "go-e2e:encryption:summarize"
)

type encryptedInput struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

type encryptionSummary struct {
	Summary string `json:"summary"`
}

type encryptedEventWaiterInput struct {
	Scope string `json:"scope"`
}

type xorKeyProvider struct{}

func (xorKeyProvider) GenerateDataKey(_ string) (hatchet.DataKey, error) {
	plaintext := make([]byte, 32)
	for i := range plaintext {
		plaintext[i] = byte(i)
	}

	return hatchet.DataKey{KeyID: "xor", Plaintext: plaintext, Wrapped: xorWithWrappingKey(plaintext)}, nil
}

func (xorKeyProvider) UnwrapDataKey(_ string, wrapped []byte) ([]byte, error) {
	return xorWithWrappingKey(wrapped), nil
}

func xorWithWrappingKey(data []byte) []byte {
	result := make([]byte, len(data))
	for i, b := range data {
		result[i] = b ^ 0x11
	}

	return result
}

func TestAwaitedResultsDecryptAndFetchedPayloadsStayCiphertext(t *testing.T) {
	ctx := newTestContext(t)

	client, err := hatchet.NewClient(hatchet.WithPayloadEncryptor(hatchet.NewPayloadEncryptor(xorKeyProvider{})))
	require.NoError(t, err)

	encryptedWorkflow := client.NewWorkflow("go-e2e-encrypted-workflow", hatchet.WithEncryptedPayloads())
	summarize := encryptedWorkflow.NewTask("summarize", func(ctx hatchet.Context, input encryptedInput) (encryptionSummary, error) {
		return encryptionSummary{Summary: input.Name + ": " + input.Role}, nil
	})
	encryptedWorkflow.NewTask("shout", func(ctx hatchet.Context, input encryptedInput) (encryptionSummary, error) {
		var summary encryptionSummary
		if err := ctx.ParentOutput(summarize, &summary); err != nil {
			return encryptionSummary{}, err
		}

		return encryptionSummary{Summary: strings.ToUpper(summary.Summary)}, nil
	}, hatchet.WithParents(summarize))

	encryptedChild := client.NewStandaloneTask("go-e2e-encrypted-child", func(ctx hatchet.Context, input any) (encryptionSummary, error) {
		return encryptionSummary{Summary: "anna karenina: child"}, nil
	}, hatchet.WithEncryptedPayloads())

	durableParentOfEncryptedChild := client.NewStandaloneDurableTask("go-e2e-durable-parent-of-encrypted-child", func(ctx hatchet.DurableContext, input any) (encryptionSummary, error) {
		childResult, err := encryptedChild.Run(ctx, nil)
		if err != nil {
			return encryptionSummary{}, err
		}

		var childOutput encryptionSummary
		if err := childResult.Into(&childOutput); err != nil {
			return encryptionSummary{}, err
		}

		return encryptionSummary{Summary: strings.ToUpper(childOutput.Summary)}, nil
	}, hatchet.WithEncryptedPayloads())

	waitForEncryptedEvent := client.NewStandaloneDurableTask("go-e2e-wait-for-encrypted-event", func(ctx hatchet.DurableContext, input encryptedEventWaiterInput) (encryptionSummary, error) {
		now, err := ctx.Now()
		if err != nil {
			return encryptionSummary{}, err
		}

		event, err := ctx.WaitForEvent(encryptedEventKey, "",
			hatchet.WithEventScope(input.Scope),
			hatchet.WithConsiderEventsSince(now.Add(-time.Minute)),
		)
		if err != nil {
			return encryptionSummary{}, err
		}

		var payload encryptedInput
		if err := hatchet.EventInto(event, &payload); err != nil {
			return encryptionSummary{}, err
		}

		return encryptionSummary{Summary: payload.Name + ": " + payload.Role}, nil
	}, hatchet.WithEncryptedPayloads())

	worker, err := client.NewWorker("go-e2e-encryption-worker",
		hatchet.WithWorkflows(encryptedWorkflow, encryptedChild, durableParentOfEncryptedChild, waitForEncryptedEvent),
	)
	require.NoError(t, err)

	cleanup, err := worker.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = cleanup() })

	pollUntil(t, ctx, func() (bool, error) {
		for _, workflowName := range []string{encryptedWorkflow.GetName(), encryptedChild.GetName(), durableParentOfEncryptedChild.GetName(), waitForEncryptedEvent.GetName()} {
			if _, err := client.Workflows().Get(ctx, workflowName); err != nil {
				return false, nil
			}
		}

		return true, nil
	})

	testRunID := uniqueID()
	workflowInput := encryptedInput{Name: "Anna Karenina", Role: "protagonist"}

	// The worker decrypts the workflow input and the parent task's output to produce this.
	ref, err := encryptedWorkflow.RunNoWait(ctx, workflowInput, hatchet.WithRunMetadata(map[string]string{"test_run_id": testRunID}))
	require.NoError(t, err)

	result, err := ref.Result()
	require.NoError(t, err)

	var shouted encryptionSummary
	require.NoError(t, result.TaskOutput("shout").Into(&shouted))
	require.Equal(t, "ANNA KARENINA: PROTAGONIST", shouted.Summary)

	// The durable task decrypts its child's result on the worker.
	durableParentResult, err := durableParentOfEncryptedChild.Run(ctx, nil)
	require.NoError(t, err)

	var durableParentOutput encryptionSummary
	require.NoError(t, durableParentResult.Into(&durableParentOutput))
	require.Equal(t, "ANNA KARENINA: CHILD", durableParentOutput.Summary)

	// The durable task decrypts the payload of the event it waited for.
	require.NoError(t, client.Events().Push(ctx, encryptedEventKey, workflowInput,
		hatchet.WithFilterScope(&testRunID),
		hatchet.WithEventMetadata(map[string]string{"test_run_id": testRunID}),
		hatchet.WithEncryptedEventPayload(),
	))

	waiterResult, err := waitForEncryptedEvent.Run(ctx, encryptedEventWaiterInput{Scope: testRunID})
	require.NoError(t, err)

	var waiterOutput encryptionSummary
	require.NoError(t, waiterResult.Into(&waiterOutput))
	require.Equal(t, "Anna Karenina: protagonist", waiterOutput.Summary)

	run, err := client.Runs().Get(ctx, ref.RunId)
	require.NoError(t, err)

	runDetails, err := client.Runs().GetDetails(ctx, uuid.MustParse(ref.RunId))
	require.NoError(t, err)

	limit := int64(20)
	metadata := []string{"test_run_id:" + testRunID}
	listedRuns, err := client.Runs().List(ctx, rest.V1WorkflowRunListParams{
		Since:              time.Now().Add(-5 * time.Minute),
		Limit:              &limit,
		AdditionalMetadata: &metadata,
	})
	require.NoError(t, err)

	legacy, err := legacyclient.New()
	require.NoError(t, err)

	listedEvents, err := listEventsByTestRunID(ctx, legacy, testRunID)
	require.NoError(t, err)

	payloadsByReadSite := map[string]any{
		"runs.get":         run,
		"runs.get_details": runDetails,
		"runs.list":        listedRuns,
		"events.list":      listedEvents,
	}

	readSitesWithPlaintext := []string{}
	for readSite, payloads := range payloadsByReadSite {
		serialized, err := json.Marshal(payloads)
		require.NoError(t, err)

		if strings.Contains(strings.ToLower(string(serialized)), encryptionPlaintext) {
			readSitesWithPlaintext = append(readSitesWithPlaintext, readSite)
		}
	}

	require.Empty(t, readSitesWithPlaintext)
}
