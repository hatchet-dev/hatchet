//go:build e2e

package e2e

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

func TestDynamicDag(t *testing.T) {
	ctx := newTestContext(t)

	dag, err := sharedClient.NewDynamicDag("dynamic-dag-"+uuid.NewString(), []hatchet.DynamicDagTask{
		{Task: testDynamicDagGreet},
		{Task: testDynamicDagShout, Parents: []*hatchet.StandaloneTask{testDynamicDagGreet}},
		{
			Task:    testDynamicDagSkipped,
			Parents: []*hatchet.StandaloneTask{testDynamicDagGreet},
			SkipIf:  hatchet.ParentCondition(testDynamicDagGreet, "output.message != ''"),
		},
	})
	require.NoError(t, err)

	created, err := dag.Create(ctx)
	require.NoError(t, err)

	recreated, err := dag.Create(ctx)
	require.NoError(t, err)
	require.Equal(t, created.GetWorkflowId(), recreated.GetWorkflowId())

	tasks := []*hatchet.StandaloneTask{testDynamicDagGreet, testDynamicDagShout, testDynamicDagSkipped}

	fetched, err := sharedClient.DynamicDags().Get(ctx, created.GetWorkflowId(), tasks)
	require.NoError(t, err)
	require.Equal(t, created.GetWorkflowId(), fetched.GetWorkflowId())
	require.Equal(t, created.GetName(), fetched.GetName())

	saved, err := created.ToJSON()
	require.NoError(t, err)

	rebuilt, err := sharedClient.DynamicDags().FromJSON(saved, tasks)
	require.NoError(t, err)

	rebuiltJSON, err := rebuilt.ToJSON()
	require.NoError(t, err)
	require.Equal(t, string(saved), string(rebuiltJSON))

	result, err := rebuilt.Run(ctx, DynamicDagInput{Name: "Hatchet"})
	require.NoError(t, err)

	greetResult, err := rebuilt.GetTaskOutput(result, testDynamicDagGreet)
	require.NoError(t, err)
	var greet DynamicDagOutput
	require.NoError(t, greetResult.Into(&greet))
	require.Equal(t, "Hello, Hatchet!", greet.Message)

	shoutResult, err := rebuilt.GetTaskOutput(result, testDynamicDagShout)
	require.NoError(t, err)
	var shout DynamicDagOutput
	require.NoError(t, shoutResult.Into(&shout))
	require.Equal(t, "HELLO, HATCHET!", shout.Message)

	skippedResult, err := rebuilt.GetTaskOutput(result, testDynamicDagSkipped)
	require.NoError(t, err)
	var skipped map[string]any
	require.NoError(t, skippedResult.Into(&skipped))
	require.Equal(t, map[string]any{"skipped": true}, skipped)
}
