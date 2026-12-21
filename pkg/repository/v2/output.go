package v2

import (
	"encoding/json"
	"strings"

	"github.com/hatchet-dev/hatchet/pkg/repository"
)

// TaskName is the task's name as the SDKs know it, v1's step readable id: what keys a run's result
// ({task name: output}) and names its StepRunResult. A phase 1 run is one task whose version row
// is the user-facing (namespaced) name and whose action id the SDKs build as
// "<version name>:<task name>" (Python _create_action_name, Go's workflow registration); the row
// keeps no readable id of its own, so the name is the action id without that prefix, and the
// version name when the action id has another shape. The prefix is matched without regard to case:
// the Python SDK lowercases the action's service name but registers the version under the name as
// written.
func TaskName(displayName, actionID string) string {
	// a DAG run, whose result is its steps'
	if actionID == "" || repository.IsDAGOrchestratorActionId(actionID) {
		return ""
	}

	// a DAG step, "<dag name>/<readable id>": the action id ends with the readable id, which the SDK
	// may have lowercased in the action (the Go SDK does); the name keeps the id as written
	if i, j := strings.LastIndexByte(actionID, ':'), strings.LastIndexByte(displayName, '/'); i >= 0 && j >= 0 && strings.EqualFold(displayName[j+1:], actionID[i+1:]) {
		return displayName[j+1:]
	}

	n := len(displayName)

	if len(actionID) > n+1 && actionID[n] == ':' && strings.EqualFold(actionID[:n], displayName) {
		return actionID[n+1:]
	}

	return displayName
}

// UnwrapOutput is a completed task's output as the worker returned it. The dispatcher stores the
// body of TASK_COMPLETED as {name: output} (the shape a waiting durable parent reads); the entry is
// taken under the first of names that is present, and a body of another shape is returned as is.
func UnwrapOutput(body []byte, names ...string) []byte {
	var wrapped map[string]json.RawMessage

	if err := json.Unmarshal(body, &wrapped); err != nil {
		return body
	}

	for _, name := range names {
		if out, ok := wrapped[name]; ok {
			return out
		}
	}

	return body
}
