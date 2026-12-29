package v2

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
)

// packedPayloadBytes bounds one payload of a packed message (wake-ups, dispatch pushes). pg_notify
// takes 8000 bytes and the payload travels base64 inside two JSON envelopes; a larger one falls
// back to a table the subscriber polls.
const packedPayloadBytes = 4000

// wakeQueue publishes the process's wake-ups, with what queued while the last publish ran packed
// into one message per partition. On Postgres every notify commits under a database-wide lock and
// holds a pool connection, so a notify per write batch, one per pushed event at ingest rates,
// slows every transaction of the engine and holds back the scheduler's read of the log.
type wakeQueue struct {
	pubsub msgqueue.PubSub
	l      *zerolog.Logger

	mu      sync.Mutex
	pending map[wakeKey][]EventRow
	running bool
}

type wakeKey struct {
	partitionID int16
	// tenantID is for the message envelope only
	tenantID uuid.UUID
}

func (q *wakeQueue) add(tenantID uuid.UUID, partitionID int16, rows []EventRow) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.pending == nil {
		q.pending = make(map[wakeKey][]EventRow)
	}

	k := wakeKey{partitionID: partitionID, tenantID: tenantID}
	q.pending[k] = append(q.pending[k], rows...)

	if !q.running {
		q.running = true
		go q.drain()
	}
}

func (q *wakeQueue) drain() {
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

		var wg sync.WaitGroup

		for k, rows := range batch {
			wg.Go(func() { q.publish(k, rows) })
		}

		wg.Wait()
	}
}

func (q *wakeQueue) publish(k wakeKey, rows []EventRow) {
	slices.SortFunc(rows, func(a, b EventRow) int { return cmp.Compare(a.ID, b.ID) })

	payloads, err := packJSON(rows)

	if err != nil {
		q.l.Error().Err(err).Msg("v2: could not encode wake-up")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	msg := &msgqueue.Message{ID: msgqueue.MsgIDV2Events, Payloads: payloads, TenantID: k.tenantID, ImmediatelyExpire: true}

	if err := q.pubsub.Pub(ctx, msgqueue.V2PartitionTopic(k.partitionID), msg); err != nil {
		q.l.Warn().Err(err).Int16("partition_id", k.partitionID).Msg("v2: could not publish wake-up")
	}
}

// packJSON packs the items, in order, into JSON arrays of at most packedPayloadBytes; an item
// larger than that goes alone.
func packJSON[T any](items []T) ([][]byte, error) {
	var (
		payloads [][]byte
		cur      []byte
	)

	for _, item := range items {
		b, err := json.Marshal(item)

		if err != nil {
			return nil, err
		}

		if len(cur) > 0 && len(cur)+1+len(b)+1 > packedPayloadBytes {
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
