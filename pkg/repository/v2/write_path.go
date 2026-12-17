package v2

import "fmt"

// WritePath is how the scheduler writes its passes. All but the first are experiments, kept to be
// compared with it (SERVER_V2_SCHEDULER_WRITER).
type WritePath string

const (
	// WritePathNamespace: each namespace loop writes its own pass, in two round trips under row locks
	WritePathNamespace WritePath = "namespace"
	// WritePathPartition: one writer per partition writes every queued pass of its namespaces as
	// one transaction
	WritePathPartition WritePath = "partition"
	// WritePathSlots: WritePathPartition, with as many writes at once across the process's partitions
	// as the connection pool has connections: a writer waits for a slot before it takes its queue
	WritePathSlots WritePath = "slots"
	// WritePathSQLGuard: assignments guard themselves in SQL, and a pass of them goes in one round trip
	WritePathSQLGuard WritePath = "sqlguard"
)

// ParseWritePath reads a write path's name; empty is WritePathNamespace.
func ParseWritePath(s string) (WritePath, error) {
	switch p := WritePath(s); p {
	case "":
		return WritePathNamespace, nil
	case WritePathNamespace, WritePathPartition, WritePathSlots, WritePathSQLGuard:
		return p, nil
	default:
		return "", fmt.Errorf("unknown v2 scheduler write path %q", s)
	}
}

// Configure sets the pass options of the write path.
func (p WritePath) Configure(pc *PassContext) {
	pc.OneTrip = p == WritePathSQLGuard
}
