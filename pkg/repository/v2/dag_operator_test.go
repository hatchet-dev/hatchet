package v2

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/hatchet-dev/hatchet/pkg/repository"
)

func TestDAGOrchestratorActionIDIsV1s(t *testing.T) {
	for _, name := range []string{"simple-dag", "Diamond_DAG", "a.b-c"} {
		id := DAGOrchestratorActionID(name)

		assert.Equal(t, repository.DAGOrchestratorActionId(name), id)
		assert.True(t, IsDAGRun(id))
		assert.True(t, repository.IsDAGOrchestratorActionId(id))
	}

	assert.False(t, IsDAGRun("svc:step_orchestrator"), "a worker's action is never an orchestrator's")
	assert.False(t, IsDAGRun(""))
}
