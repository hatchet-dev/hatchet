package v2

import (
	"context"
	"sync"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
)

// subscribedWorker is a worker's action stream on this process.
type subscribedWorker struct {
	workerID  uuid.UUID
	sessionID uuid.UUID
	tenantID  uuid.UUID
	namespace string

	mu     sync.Mutex
	sendFn func(*contracts.AssignedAction) error
}

func (w *subscribedWorker) send(action *contracts.AssignedAction) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.sendFn(action)
}

func spanFrom(ctx context.Context) trace.Span {
	return trace.SpanFromContext(ctx)
}
