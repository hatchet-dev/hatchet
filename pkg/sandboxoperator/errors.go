package sandboxoperator

import (
	"context"
	"errors"
	"net"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const internalErrorMessage = "internal error; see the sandbox operator logs"

func userMessage(err error) string {
	if err == nil {
		return ""
	}
	var pgErr *pgconn.PgError
	var netErr net.Error
	if errors.As(err, &pgErr) || errors.Is(err, pgx.ErrNoRows) || errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return internalErrorMessage
	}
	return err.Error()
}
