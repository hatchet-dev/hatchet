package dagoperator

// StepStatus is where a step of a DAG run is, as the run's log has it.
type StepStatus int

const (
	// StepRunning: spawned and not finished
	StepRunning StepStatus = iota
	StepCompleted
	StepSkipped
	StepFailed
	StepCancelled
)

func (s StepStatus) final() bool {
	return s != StepRunning
}

// Step is a step of a DAG: Name is its readable id, Parents the names of the steps it runs after.
type Step struct {
	Name    string
	Parents []string
}

// DAG is a DAG's shape. OnFailure is the name of its on-failure step, "" for none.
type DAG struct {
	Steps     []Step
	OnFailure string
}

// Spawn is a step to create: to run (StepRunning), or already final (StepSkipped, StepCancelled).
type Spawn struct {
	Step   string
	Status StepStatus
}

// Decision is what a DAG run does next. Spawn is empty once nothing more can start until a running
// step finishes. Done is set once every step is final: Status is then the run's (StepCompleted,
// StepFailed or StepCancelled), and FailedStep, for a failed run, the step whose error it fails with.
type Decision struct {
	Spawn      []Spawn
	Done       bool
	Status     StepStatus
	FailedStep string
}

// Next decides a DAG run's next step from its shape and its log alone: steps has the status of
// every step the run has spawned, by name. It is the DAG operator's rule without conditions:
//
//   - a step starts once every parent is final: cancelled if a parent failed or was cancelled,
//     skipped if every parent was skipped, run otherwise;
//   - the on-failure step starts once a step has failed, and is skipped once every step is final
//     with none failed;
//   - the run is done once every step is final, failed if one failed (the first, in step order, the
//     on-failure step last), else cancelled if one was cancelled, else completed.
//
// A step decided skipped or cancelled is created final, so the steps after it are decided in the
// same call. Spawns are in step order, each round of the cascade after the one before.
func Next(dag DAG, steps map[string]StepStatus) Decision {
	status := make(map[string]StepStatus, len(steps))

	for name, s := range steps {
		status[name] = s
	}

	var d Decision

	for progressed := true; progressed; {
		progressed = false

		for _, step := range dag.Steps {
			if _, spawned := status[step.Name]; spawned {
				continue
			}

			s, ready := startAs(step, status)

			if !ready {
				continue
			}

			status[step.Name] = s
			d.Spawn = append(d.Spawn, Spawn{Step: step.Name, Status: s})
			progressed = progressed || s.final()
		}
	}

	allFinal, failed := true, ""

	for _, step := range dag.Steps {
		s, spawned := status[step.Name]

		if !spawned || !s.final() {
			allFinal = false
		} else if s == StepFailed && failed == "" {
			failed = step.Name
		}
	}

	if dag.OnFailure != "" {
		if _, spawned := status[dag.OnFailure]; !spawned && (failed != "" || allFinal) {
			s := StepRunning

			if failed == "" {
				s = StepSkipped
			}

			status[dag.OnFailure] = s
			d.Spawn = append(d.Spawn, Spawn{Step: dag.OnFailure, Status: s})
		}

		if s, spawned := status[dag.OnFailure]; !spawned || !s.final() {
			return d
		}
	}

	if !allFinal {
		return d
	}

	d.Done, d.Status = true, StepCompleted

	switch {
	case failed != "":
		d.Status, d.FailedStep = StepFailed, failed
	case dag.OnFailure != "" && status[dag.OnFailure] == StepFailed:
		d.Status, d.FailedStep = StepFailed, dag.OnFailure
	case cancelled(dag, status):
		d.Status = StepCancelled
	}

	return d
}

// startAs is how a step starts, once every parent is final.
func startAs(step Step, status map[string]StepStatus) (StepStatus, bool) {
	skipped := 0

	for _, p := range step.Parents {
		s, spawned := status[p]

		if !spawned || !s.final() {
			return 0, false
		}

		if s == StepSkipped {
			skipped++
		}
	}

	for _, p := range step.Parents {
		if s := status[p]; s == StepFailed || s == StepCancelled {
			return StepCancelled, true
		}
	}

	if len(step.Parents) > 0 && skipped == len(step.Parents) {
		return StepSkipped, true
	}

	return StepRunning, true
}

func cancelled(dag DAG, status map[string]StepStatus) bool {
	for _, step := range dag.Steps {
		if status[step.Name] == StepCancelled {
			return true
		}
	}

	return dag.OnFailure != "" && status[dag.OnFailure] == StepCancelled
}
