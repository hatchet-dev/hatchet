package v2

import (
	"errors"
)

// The reasons a command that names an existing task does not apply. A command checks them on the
// rows it has locked, before it writes anything, and its transaction then rolls back whole.
var (
	errTaskNotActive   = errors.New("task is not active")
	errStaleInvocation = errors.New("durable task invocation is stale")
)

// IsTaskNotActive: a worker's report cannot apply because the task is finalized (or unknown to the
// tenant), or because it comes from an attempt that has since been requeued. Either way it is a
// duplicate or arrives too late, and is dropped rather than retried.
func IsTaskNotActive(err error) bool {
	return errors.Is(err, errTaskNotActive)
}

// IsStaleInvocation: a durable task request came from an invocation that has been superseded, or
// from a process whose view of the task's log is behind.
func IsStaleInvocation(err error) bool {
	return errors.Is(err, errStaleInvocation)
}
