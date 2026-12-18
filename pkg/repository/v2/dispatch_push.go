package v2

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
)

// dispatchPayloadBytes bounds one payload of packed dispatch messages. pg_notify takes 8000 bytes
// and the payload travels base64 inside two JSON envelopes; a larger one falls back to a table the
// subscriber polls.
const dispatchPayloadBytes = 4000

// packDispatch packs the messages, in order, into JSON arrays of at most dispatchPayloadBytes; a
// message larger than that goes alone.
func packDispatch(msgs []*DispatchMessage) ([][]byte, error) {
	var (
		payloads [][]byte
		cur      []byte
	)

	for _, m := range msgs {
		b, err := json.Marshal(m)

		if err != nil {
			return nil, err
		}

		if len(cur) > 0 && len(cur)+1+len(b)+1 > dispatchPayloadBytes {
			payloads = append(payloads, append(cur, ']'))
			cur = nil
		}

		if len(cur) == 0 {
			cur = append([]byte{'['}, b...)
		} else {
			cur = append(append(cur, ','), b...)
		}
	}

	if len(cur) > 0 {
		payloads = append(payloads, append(cur, ']'))
	}

	return payloads, nil
}

// DecodeDispatchPayload is the dispatch messages of one payload: a packed array, or a single
// message from a process that pushes them one per payload.
func DecodeDispatchPayload(payload []byte) ([]*DispatchMessage, error) {
	if len(payload) > 0 && payload[0] == '[' {
		var msgs []*DispatchMessage

		err := json.Unmarshal(payload, &msgs)

		return msgs, err
	}

	dm := &DispatchMessage{}

	if err := json.Unmarshal(payload, dm); err != nil {
		return nil, err
	}

	return []*DispatchMessage{dm}, nil
}

// dispatchQueue publishes the scheduler's pushes off the pass: a pass waiting on each notify's
// commit, which Postgres serializes database-wide, caps how fast a namespace can assign. One
// drain at a time keeps each process's messages in the order they were pushed, and what queues
// while a drain publishes goes out packed in the next.
type dispatchQueue struct {
	mu      sync.Mutex
	pending []queuedDispatch
	running bool
}

type queuedDispatch struct {
	processID, tenantID uuid.UUID
	msgs                []*DispatchMessage
}

func (q *dispatchQueue) push(r *sharedRepository, pubsub msgqueue.PubSub, processID, tenantID uuid.UUID, msgs []*DispatchMessage) {
	if pubsub == nil || len(msgs) == 0 {
		return
	}

	q.mu.Lock()
	defer q.mu.Unlock()

	q.pending = append(q.pending, queuedDispatch{processID: processID, tenantID: tenantID, msgs: msgs})

	if !q.running {
		q.running = true
		go q.drain(r, pubsub)
	}
}

func (q *dispatchQueue) drain(r *sharedRepository, pubsub msgqueue.PubSub) {
	for {
		q.mu.Lock()
		batch := q.pending
		q.pending = nil

		if len(batch) == 0 {
			q.running = false
			q.mu.Unlock()

			return
		}

		q.mu.Unlock()

		type key struct{ processID, tenantID uuid.UUID }

		var order []key

		byKey := make(map[key][]*DispatchMessage)

		for _, d := range batch {
			k := key{d.processID, d.tenantID}

			if _, ok := byKey[k]; !ok {
				order = append(order, k)
			}

			byKey[k] = append(byKey[k], d.msgs...)
		}

		for _, k := range order {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			pushDispatch(ctx, r, pubsub, k.processID, k.tenantID, byKey[k])
			cancel()
		}
	}
}
