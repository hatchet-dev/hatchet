package v2

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReplayFromAStepKeepsCompletedStepsNotAfterIt(t *testing.T) {
	// a -> b -> c, and d on its own; the on-failure step ran because b failed
	cfg := &TaskConfig{
		Steps: []*TaskConfig{
			{StepReadableID: "c", Parents: []string{"b"}},
			{StepReadableID: "b", Parents: []string{"a"}},
			{StepReadableID: "a"},
			{StepReadableID: "d"},
		},
		OnFailure: &TaskConfig{StepReadableID: "on_failure"},
	}

	step := func(node int64, name, status string) *keptStep {
		return &keptStep{
			entry:     DurableEntryHeader{NodeID: node, Step: name, DAG: true},
			satisfied: &DurableEntryHeader{NodeID: node, Status: status, DAG: true},
		}
	}

	steps := map[int64]*keptStep{
		1: step(1, "a", string(TaskFinalStatusCompleted)),
		2: step(2, "d", string(TaskFinalStatusCompleted)),
		3: step(3, "b", string(TaskFinalStatusFailed)),
		4: step(4, "c", string(TaskFinalStatusCancelled)),
		5: step(5, "on_failure", string(TaskFinalStatusCompleted)),
	}

	names := func(kept []*keptStep) []string {
		var out []string

		for _, k := range kept {
			out = append(out, k.entry.Step)
		}

		return out
	}

	assert.Equal(t, []string{"a", "d"}, names(keptSteps(cfg, "b", steps)))
	assert.Equal(t, []string{"d"}, names(keptSteps(cfg, "a", steps)))

	// a step still running when the run ended has no result to keep
	steps[2].satisfied = nil
	assert.Equal(t, []string{"a"}, names(keptSteps(cfg, "c", steps)))
}
