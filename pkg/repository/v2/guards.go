package v2

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// The codes a write is refused with. V2C01 and V2P02 are SQLSTATEs raised in sql/schema/v2.sql; the
// others are the refusals of the guards in transitions.go.
const (
	codeTaskNotActive    = "V2T01"
	codeTaskOtherStatus  = "V2T02"
	codeTaskOtherAttempt = "V2T03"
	codeTaskNotFinal     = "V2T04"
	codeStaleInvocation  = "V2D01"
	codeDurableLogMoved  = "V2D02"
	codeWorkerNotUp      = "V2W01"
	codeSealedChunk      = "V2C01"
	codeNotConsumer      = "V2P02"
	// Postgres's own unique_violation, the primary key of a row created twice
	codeUniqueViolation = "23505"
)

// isUniqueViolation: err is Postgres's unique_violation on the named constraint.
func isUniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError

	return errors.As(err, &pgErr) && pgErr.Code == codeUniqueViolation && pgErr.ConstraintName == constraint
}

func guardCode(err error) string {
	var refusal *guardError

	if errors.As(err, &refusal) {
		return refusal.code
	}

	var pgErr *pgconn.PgError

	if errors.As(err, &pgErr) {
		return pgErr.Code
	}

	return ""
}

// IsTaskNotActive: a worker's report cannot apply because the task is finalized (or unknown to the
// tenant), because it is not assigned to a worker (queued again after its assignment was lost), or
// because the report comes from an attempt that has since been requeued. Either way it is a
// duplicate or arrives too late, and is dropped rather than retried.
func IsTaskNotActive(err error) bool {
	code := guardCode(err)
	return code == codeTaskNotActive || code == codeTaskOtherStatus || code == codeTaskOtherAttempt
}

// IsStaleInvocation: a durable task request came from an invocation that has been superseded, or
// from a process whose view of the task's log is behind.
func IsStaleInvocation(err error) bool {
	code := guardCode(err)
	return code == codeStaleInvocation || code == codeDurableLogMoved
}

// IsDurableLogMoved: a spawn named a node that is no longer the end of the durable task's log,
// because another spawn of the same invocation extended it first. The caller reads the log's end
// again and retries; a superseded invocation (V2D01) is not this.
func IsDurableLogMoved(err error) bool {
	return guardCode(err) == codeDurableLogMoved
}

// IsTaskNotFinal: a replay cannot apply because the run is live, was replayed already, or is
// unknown to the tenant.
func IsTaskNotFinal(err error) bool {
	return guardCode(err) == codeTaskNotFinal
}

// retryOnSealedChunk runs write, and once more after a V2C01: the chunk the cached placement named
// was sealed under the writer (the roller seals a rolled chunk one grace period later; this
// process's copy was older than that), so the copy is refreshed and the write resolves the active
// chunk again. A write batch is one transaction, so a refused batch applied nothing.
func (r *viewController) retryOnSealedChunk(ctx context.Context, write func() error) error {
	err := write()

	if guardCode(err) != codeSealedChunk {
		return err
	}

	if err := r.partitions.Refresh(ctx); err != nil {
		return err
	}

	return write()
}
