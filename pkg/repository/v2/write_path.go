package v2

import "fmt"

// WritePath is how the scheduler writes its passes (SERVER_V2_SCHEDULER_WRITER). The default is
// WritePathPartition; the others are kept to be compared with it.
type WritePath string

const (
	// WritePathPartition: each partition's pool of writers takes the queued passes of its
	// namespaces, every write one transaction of several passes; their assignments guard
	// themselves in SQL, so a write goes in one round trip
	WritePathPartition WritePath = "partition"
	// WritePathSlots: WritePathPartition, with as many writes at once across the process's partitions
	// as the connection pool has connections: a writer waits for a slot before it takes its queue
	WritePathSlots WritePath = "slots"
	// WritePathSQLGuard: each namespace loop writes its own pass, its assignments guarded in SQL and
	// sent in one round trip
	WritePathSQLGuard WritePath = "sqlguard"
	// WritePathNamespace: each namespace loop writes its own pass, in two round trips under row locks
	WritePathNamespace WritePath = "namespace"
)

// ParseWritePath reads a write path's name; empty is WritePathPartition.
func ParseWritePath(s string) (WritePath, error) {
	switch p := WritePath(s); p {
	case "":
		return WritePathPartition, nil
	case WritePathNamespace, WritePathPartition, WritePathSlots, WritePathSQLGuard:
		return p, nil
	default:
		return "", fmt.Errorf("unknown v2 scheduler write path %q", s)
	}
}

// Configure sets the pass options of the write path.
func (p WritePath) Configure(pc *PassContext) {
	pc.OneTrip = p != WritePathNamespace
}
