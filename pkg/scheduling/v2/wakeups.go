package v2

import (
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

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
	notify(w.ready)
}

func (w *wakeups) slot(tenantNamespaceID int64) *heldWakeups {
	h, ok := w.held[tenantNamespaceID]

	if !ok {
		h = &heldWakeups{}
		w.held[tenantNamespaceID] = h
	}

	return h
}
