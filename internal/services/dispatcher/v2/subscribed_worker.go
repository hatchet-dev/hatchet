package v2

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
)

// subscribedWorker is a worker's action stream on this process.
type subscribedWorker struct {
	tenantID  uuid.UUID
	namespace string
	// since is when the stream came up; cancel ends it (the scheduler's verdict that the worker
	// is down, when the verdict is about this stream and not a newer one)
	since  time.Time
	cancel context.CancelFunc

	mu     sync.Mutex
	sendFn func(*contracts.AssignedAction) error
}

func (w *subscribedWorker) send(action *contracts.AssignedAction) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.sendFn(action)
}
