package v2

import (
	"sync"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// wakeups holds the wake-up rows the partition's input loop has not handed on yet, by namespace.
// A namespace's wake-ups merge up to limit rows; past it the namespace holds no rows, only the note
// that its log must be read, and the wake-ups after that are absorbed: one read returns them all.
// What is held is bounded by the namespaces, and under load reads replace wake-ups, not add to them.
type wakeups struct {
	limit int

	mu   sync.Mutex
	held map[int64]*heldWakeups

	// ready holds a signal while something may be waiting to be taken
	ready chan struct{}
}

type heldWakeups struct {
	rows []repov2.EventRow
	// read is set once the rows were let go: the log has them, and everything after them
	read bool
}

func newWakeups(limit int) *wakeups {
	return &wakeups{limit: limit, held: make(map[int64]*heldWakeups), ready: make(chan struct{}, 1)}
}

// put holds a wake-up's rows.
func (w *wakeups) put(rows []repov2.EventRow) {
	w.mu.Lock()

	for _, row := range rows {
		h := w.slot(row.TenantNamespaceID)

		if h.read {
			continue
		}

		if len(h.rows) >= w.limit {
			h.rows, h.read = nil, true
			continue
		}

		h.rows = append(h.rows, row)
	}

	w.mu.Unlock()
	w.signal()
}

// readFor notes that a namespace's log must be read: what it holds is let go, the read returns it.
func (w *wakeups) readFor(tenantNamespaceID int64) {
	w.mu.Lock()
	h := w.slot(tenantNamespaceID)
	h.rows, h.read = nil, true
	w.mu.Unlock()

	w.signal()
}

// take hands over what the namespaces accepting rows hold: their rows, and the namespaces whose
// log must be read instead. A namespace not accepting keeps what it holds until it is.
func (w *wakeups) take(accepting func(tenantNamespaceID int64) bool) (rows []repov2.EventRow, read []int64) {
	w.mu.Lock()
	defer w.mu.Unlock()

	for tenantNamespaceID, h := range w.held {
		if !accepting(tenantNamespaceID) {
			continue
		}

		if h.read {
			read = append(read, tenantNamespaceID)
		} else {
			rows = append(rows, h.rows...)
		}

		delete(w.held, tenantNamespaceID)
	}

	return rows, read
}

// signal asks the input loop to take what is held, as when a namespace starts accepting again.
func (w *wakeups) signal() {
	select {
	case w.ready <- struct{}{}:
	default:
	}
}

func (w *wakeups) slot(tenantNamespaceID int64) *heldWakeups {
	h, ok := w.held[tenantNamespaceID]

	if !ok {
		h = &heldWakeups{}
		w.held[tenantNamespaceID] = h
	}

	return h
}
