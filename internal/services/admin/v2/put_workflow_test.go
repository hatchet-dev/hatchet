//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
)

func TestPutTaskConfigOptsRefusesInvalidWorkflows(t *testing.T) {
	task := func(id string, parents ...string) *contracts.CreateTaskOpts {
		return &contracts.CreateTaskOpts{ReadableId: id, Action: "service:run", Parents: parents}
	}
	limited := task("a")
	limited.RateLimits = []*contracts.CreateTaskRateLimit{{Key: "api"}, {Key: "api"}}

	for _, tc := range []struct {
		name      string
		tasks     []*contracts.CreateTaskOpts
		onFailure *contracts.CreateTaskOpts
		want      string
	}{
		{name: "duplicate task", tasks: []*contracts.CreateTaskOpts{task("a"), task("a")}, want: "declared twice"},
		{name: "unknown parent", tasks: []*contracts.CreateTaskOpts{task("a", "b")}, want: "not a task of the workflow"},
		{name: "cycle", tasks: []*contracts.CreateTaskOpts{task("a", "b"), task("b", "a")}, want: "in a cycle"},
		{name: "on-failure task with a bad name", tasks: []*contracts.CreateTaskOpts{task("a")}, onFailure: task("not ok!"), want: "on-failure task readable id"},
		{name: "on-failure task with a taken name", tasks: []*contracts.CreateTaskOpts{task("a")}, onFailure: task("a"), want: "readable id of its own"},
		{name: "two rate limits on one key", tasks: []*contracts.CreateTaskOpts{limited}, want: "two rate limits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := putTaskConfigOpts(&contracts.CreateWorkflowVersionRequest{Name: "workflow", Tasks: tc.tasks, OnFailureTask: tc.onFailure})

			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestPutTaskConfigOptsKeepsRequiresAuth(t *testing.T) {
	task, cleanup := &contracts.CreateTaskOpts{ReadableId: "a", Action: "service:run"}, &contracts.CreateTaskOpts{ReadableId: "b", Action: "service:clean"}

	for name, onFailure := range map[string]*contracts.CreateTaskOpts{"single task": nil, "DAG": cleanup} {
		t.Run(name, func(t *testing.T) {
			opts, err := putTaskConfigOpts(&contracts.CreateWorkflowVersionRequest{Name: "workflow", Tasks: []*contracts.CreateTaskOpts{task}, OnFailureTask: onFailure, RequiresAuth: true})

			require.NoError(t, err)
			assert.True(t, opts.RequiresAuth)
		})
	}
}

func TestPutTaskConfigOptsMakesADAGOfAnythingButOneTask(t *testing.T) {
	req := &contracts.CreateWorkflowVersionRequest{Name: "workflow", Tasks: []*contracts.CreateTaskOpts{{ReadableId: "a", Action: "service:run"}}}

	single, err := putTaskConfigOpts(req)
	require.NoError(t, err)
	assert.False(t, single.IsDAG())
	assert.Equal(t, "service:run", single.ActionID)

	req.OnFailureTask = &contracts.CreateTaskOpts{ReadableId: "b", Action: "service:clean"}

	dag, err := putTaskConfigOpts(req)
	require.NoError(t, err)
	assert.True(t, dag.IsDAG())
}
