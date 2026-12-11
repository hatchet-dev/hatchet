package v2

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// SQLSTATEs raised by the guard functions in sql/schema/v2.sql. A guard is the first statement of
// a write batch; when it raises, nothing in the batch applied.
const (
	codeTaskNotActive    = "V2T01"
	codeTaskOtherAttempt = "V2T03"
	codeTaskNotFinal     = "V2T04"
	codeStaleInvocation  = "V2D01"
	codeDurableLogMoved  = "V2D02"
	codeNotConsumer      = "V2P02"
)

func guardCode(err error) string {
	var pgErr *pgconn.PgError

	if errors.As(err, &pgErr) {
		return pgErr.Code
	}

	return ""
}

// IsTaskNotActive: a worker's report cannot apply because the task is finalized (or unknown to the
// tenant), or because it comes from an attempt that has since been requeued. Either way it is a
// duplicate or arrives too late, and is dropped rather than retried.
func IsTaskNotActive(err error) bool {
	code := guardCode(err)
	return code == codeTaskNotActive || code == codeTaskOtherAttempt
}

// IsStaleInvocation: a durable task request came from an invocation that has been superseded, or
// from a process whose view of the task's log is behind.
func IsStaleInvocation(err error) bool {
	code := guardCode(err)
	return code == codeStaleInvocation || code == codeDurableLogMoved
}

// IsTaskNotFinal: a replay cannot apply because the run is live, was replayed already, or is
// unknown to the tenant.
func IsTaskNotFinal(err error) bool {
	return guardCode(err) == codeTaskNotFinal
}
