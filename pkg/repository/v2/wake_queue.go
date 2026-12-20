package v2

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
)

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
