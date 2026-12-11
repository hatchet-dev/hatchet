package dagoperator

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// diamond: a -> (b, c) -> d, with an on-failure step
var diamond = DAG{
	Steps: []Step{
		{Name: "a"},
		{Name: "b", Parents: []string{"a"}},
		{Name: "c", Parents: []string{"a"}},
		{Name: "d", Parents: []string{"b", "c"}},
	},
	OnFailure: "on_failure",
}

func TestNextStartsTheRoots(t *testing.T) {
	d := Next(diamond, nil)

	assert.Equal(t, []Spawn{{Step: "a", Status: StepRunning}}, d.Spawn)
	assert.False(t, d.Done)
}

func TestNextWaitsForRunningSteps(t *testing.T) {
	d := Next(diamond, map[string]StepStatus{"a": StepRunning})

	assert.Empty(t, d.Spawn)
	assert.False(t, d.Done)
}

func TestNextStartsAStepOnceEveryParentIsFinal(t *testing.T) {
	d := Next(diamond, map[string]StepStatus{"a": StepCompleted})
	assert.Equal(t, []Spawn{{Step: "b", Status: StepRunning}, {Step: "c", Status: StepRunning}}, d.Spawn)

	d = Next(diamond, map[string]StepStatus{"a": StepCompleted, "b": StepCompleted, "c": StepRunning})
	assert.Empty(t, d.Spawn)

	d = Next(diamond, map[string]StepStatus{"a": StepCompleted, "b": StepCompleted, "c": StepCompleted})
	assert.Equal(t, []Spawn{{Step: "d", Status: StepRunning}}, d.Spawn)
}

func TestNextSkipsTheOnFailureStepOfARunThatSucceeded(t *testing.T) {
	all := map[string]StepStatus{"a": StepCompleted, "b": StepCompleted, "c": StepCompleted, "d": StepCompleted}

	d := Next(diamond, all)
	assert.Equal(t, []Spawn{{Step: "on_failure", Status: StepSkipped}}, d.Spawn)
	assert.True(t, d.Done)
	assert.Equal(t, StepCompleted, d.Status)

	all["on_failure"] = StepSkipped
	d = Next(diamond, all)
	assert.Empty(t, d.Spawn)
	assert.True(t, d.Done)
	assert.Equal(t, StepCompleted, d.Status)
}

func TestNextCancelsWhatAFailureBlocksAndRunsOnFailure(t *testing.T) {
	d := Next(diamond, map[string]StepStatus{"a": StepCompleted, "b": StepFailed, "c": StepRunning})

	// d waits for c; the on-failure step starts at once
	assert.Equal(t, []Spawn{{Step: "on_failure", Status: StepRunning}}, d.Spawn)
	assert.False(t, d.Done)

	d = Next(diamond, map[string]StepStatus{"a": StepCompleted, "b": StepFailed, "c": StepCompleted, "on_failure": StepCompleted})
	assert.Equal(t, []Spawn{{Step: "d", Status: StepCancelled}}, d.Spawn)
	assert.True(t, d.Done)
	assert.Equal(t, StepFailed, d.Status)
	assert.Equal(t, "b", d.FailedStep)
}

func TestNextCascadesStepsCreatedFinal(t *testing.T) {
	chain := DAG{Steps: []Step{{Name: "a"}, {Name: "b", Parents: []string{"a"}}, {Name: "c", Parents: []string{"b"}}}}

	d := Next(chain, map[string]StepStatus{"a": StepCancelled})
	assert.Equal(t, []Spawn{{Step: "b", Status: StepCancelled}, {Step: "c", Status: StepCancelled}}, d.Spawn)
	assert.True(t, d.Done)
	assert.Equal(t, StepCancelled, d.Status)

	d = Next(chain, map[string]StepStatus{"a": StepSkipped})
	assert.Equal(t, []Spawn{{Step: "b", Status: StepSkipped}, {Step: "c", Status: StepSkipped}}, d.Spawn)
	assert.True(t, d.Done)
	assert.Equal(t, StepCompleted, d.Status)
}

func TestNextSkipsOnlyWhenEveryParentWasSkipped(t *testing.T) {
	d := Next(diamond, map[string]StepStatus{"a": StepCompleted, "b": StepSkipped, "c": StepCompleted})

	assert.Equal(t, []Spawn{{Step: "d", Status: StepRunning}}, d.Spawn)
}

func TestNextFailsWithTheOnFailureStepsError(t *testing.T) {
	d := Next(diamond, map[string]StepStatus{"a": StepFailed, "b": StepCancelled, "c": StepCancelled, "d": StepCancelled, "on_failure": StepFailed})

	assert.True(t, d.Done)
	assert.Equal(t, StepFailed, d.Status)
	assert.Equal(t, "a", d.FailedStep, "the first failed step, the on-failure step last")

	d = Next(diamond, map[string]StepStatus{"a": StepCompleted, "b": StepCompleted, "c": StepCompleted, "d": StepCompleted, "on_failure": StepFailed})
	assert.Equal(t, "on_failure", d.FailedStep)
}

func TestNextWithoutOnFailure(t *testing.T) {
	single := DAG{Steps: []Step{{Name: "a"}}}

	d := Next(single, map[string]StepStatus{"a": StepCompleted})
	assert.Empty(t, d.Spawn)
	assert.True(t, d.Done)
	assert.Equal(t, StepCompleted, d.Status)
}
