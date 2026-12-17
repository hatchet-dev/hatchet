package v2

import (
	"sync"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
)

// subscribedWorker is a worker's action stream on this process.
type subscribedWorker struct {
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
