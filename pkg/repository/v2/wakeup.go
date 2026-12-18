package v2

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
)

// EventRow is an event as a cursor read of the log returns it: the row without its body. The
// wake-up a writer publishes after its batch commits carries the batch's rows in this shape, and
// the scheduler applies them exactly as it applies rows it read from the log itself, routing each
// by its TenantNamespaceID. There is no tenant on the row: the tenant is the namespace's. ChunkID
// is the chunk the row was written to: a reader that wants the body (the run subscriptions, for a
// completed run's output) reads it there by primary key, with no lookup of the chunk.
type EventRow struct {
	ID                int64           `json:"id"`
	TenantNamespaceID int64           `json:"tenant_namespace_id"`
	TopicID           uuid.UUID       `json:"topic_id"`
	Kind              EventKind       `json:"kind"`
	InsertedAt        time.Time       `json:"inserted_at"`
	Header            json.RawMessage `json:"header"`
	ChunkID           int64           `json:"chunk_id"`
}

// wakeup is the message one write batch publishes once it has committed: the events the batch
// appended, on the subject of the partition they were written to. A batch is one namespace, so
// one partition. Delivery is best effort and nothing here retries: a lost wake-up is recovered by
// the scheduler's tail of the partition's log.
type wakeup struct {
	packer *wakeupPacker
	// tenantID is the namespace's tenant, for the message envelope only; the rows do not carry it
	tenantID uuid.UUID
	place    Placement
	events   []*AppendedEvent
}

func (r *viewController) newWakeup(tenantID uuid.UUID, place Placement) *wakeup {
	return &wakeup{packer: r.wakeups, tenantID: tenantID, place: place}
}

// append frames the header and the body, queues the event onto p and records it for the wake-up.
func (w *wakeup) append(ctx context.Context, log EventLog, p *Pipeline, topicID uuid.UUID, kind EventKind, header any, body []byte) error {
	payload, err := Frame(header, body)

	if err != nil {
		return err
	}

	w.events = append(w.events, log.Append(ctx, p, w.place, topicID, kind, payload))

	return nil
}

// publish sends the wake-up. Call it only once the batch has committed. It returns at once: the
// publish itself runs off the caller's path, because on Postgres pub/sub a publish is a round trip
// (SELECT pg_notify) and the caller is an RPC response or the hand-off of a satisfied entry to its
// worker; the process's packer joins it with the other wake-ups of its partition committed within
// the same millisecond. The scheduler takes a wake-up in any order (observe, and the pointer
// rule), and a wake-up that is lost is the tail's to recover, as before.
func (w *wakeup) publish(ctx context.Context) {
	if w.packer == nil || len(w.events) == 0 {
		return
	}

	w.packer.add(w.place.PartitionID, w.tenantID, w.rows())
}

// rows is the batch's written events, in id order.
func (w *wakeup) rows() []EventRow {
	rows := make([]EventRow, len(w.events))

	for i, e := range w.events {
		rows[i] = e.EventRow
	}

	return rows
}

// wakeupLinger is the longest a wake-up waits for the others of its partition before it is
// published. One write batch is one wake-up, and at 10k events/s of single-task triggers that was
// 10k pg_notify round trips a second on the ingest side and 10k messages a second (a goroutine and
// three decodes each) on every subscriber. A wake-up that follows a quiet spell goes out at once;
// one that follows another within the linger waits for it, so that under a sustained rate a
// partition publishes one message per linger carrying every row committed meanwhile.
const wakeupLinger = time.Millisecond

// wakeupPayloadLimit bounds one packed payload: pg_notify refuses a wrapped message above 8000
// bytes and the pub/sub then falls back to a durable row polled once a second, which the wake-up
// path must never hit. The envelope base64-encodes the payload (4/3) and adds some 230 bytes of
// its own, so 5500 bytes of rows is about 7600 on the wire.
const wakeupPayloadLimit = 5500

// wakeupPacker joins the wake-ups a process publishes, per partition and tenant, into as few
// messages as the linger allows, each payload a JSON array of rows under the NOTIFY limit.
type wakeupPacker struct {
	pubsub msgqueue.PubSub
	l      *zerolog.Logger

	mu      sync.Mutex
	pending map[wakeupKey]*packedWakeup
	// lastSent is when each key last published, for the linger's quiet-spell rule
	lastSent map[wakeupKey]time.Time
}

type wakeupKey struct {
	partitionID int16
	tenantID    uuid.UUID
}

// packedWakeup is a key's rows waiting for the linger, already encoded, cut into payloads.
type packedWakeup struct {
	payloads [][]json.RawMessage
	sizes    []int
	first    int64
	n        int
	timer    *time.Timer
}

func newWakeupPacker(pubsub msgqueue.PubSub, l *zerolog.Logger) *wakeupPacker {
	if pubsub == nil {
		return nil
	}

	return &wakeupPacker{pubsub: pubsub, l: l, pending: make(map[wakeupKey]*packedWakeup), lastSent: make(map[wakeupKey]time.Time)}
}

// add queues a batch's rows for its partition and tenant: published at once after a quiet spell,
// else with the key's next flush, at the latest one linger after the key's last publish.
func (p *wakeupPacker) add(partitionID int16, tenantID uuid.UUID, rows []EventRow) {
	key := wakeupKey{partitionID: partitionID, tenantID: tenantID}

	p.mu.Lock()

	pw, waiting := p.pending[key]

	if !waiting {
		pw = &packedWakeup{first: rows[0].ID}
		p.pending[key] = pw
	}

	for _, row := range rows {
		enc, err := json.Marshal(row)

		if err != nil {
			p.l.Error().Err(err).Msg("v2: could not encode wake-up row")
			continue
		}

		// the row goes into the open payload while it stays under the limit, else opens a new one
		// (a single row above the limit is a payload of its own, and the pub/sub's fallback)
		last := len(pw.payloads) - 1

		if last < 0 || pw.sizes[last]+len(enc)+1 > wakeupPayloadLimit {
			pw.payloads = append(pw.payloads, nil)
			pw.sizes = append(pw.sizes, 2)
			last++
		}

		pw.payloads[last] = append(pw.payloads[last], enc)
		pw.sizes[last] += len(enc) + 1
		pw.n++
	}

	if waiting {
		p.mu.Unlock()
		return
	}

	since := time.Since(p.lastSent[key])

	if since >= wakeupLinger {
		// a quiet spell: nothing to wait for
		delete(p.pending, key)
		p.lastSent[key] = time.Now()
		p.mu.Unlock()

		go p.send(key, pw)

		return
	}

	pw.timer = time.AfterFunc(wakeupLinger-since, func() { p.flush(key) })
	p.mu.Unlock()
}

// flush publishes what a key holds, at the end of its linger.
func (p *wakeupPacker) flush(key wakeupKey) {
	p.mu.Lock()
	pw := p.pending[key]
	delete(p.pending, key)
	p.lastSent[key] = time.Now()
	p.mu.Unlock()

	if pw != nil {
		p.send(key, pw)
	}
}

// send publishes one packed wake-up: one message, one payload per group of rows under the limit,
// bounded on its own (the batch's RPC has long returned).
func (p *wakeupPacker) send(key wakeupKey, pw *packedWakeup) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	payloads := make([]json.RawMessage, len(pw.payloads))

	for i, rows := range pw.payloads {
		enc, err := json.Marshal(rows)

		if err != nil {
			p.l.Error().Err(err).Msg("v2: could not encode wake-up")
			return
		}

		payloads[i] = enc
	}

	msg, err := msgqueue.NewTenantMessage(key.tenantID, msgqueue.MsgIDV2Events, true, false, payloads...)

	if err != nil {
		p.l.Error().Err(err).Msg("v2: could not encode wake-up")
		return
	}

	if err := p.pubsub.Pub(ctx, msgqueue.V2PartitionTopic(key.partitionID), msg); err != nil {
		p.l.Warn().Err(err).Int16("partition_id", key.partitionID).Msg("v2: could not publish wake-up")
		return
	}

	p.l.Debug().Int16("partition_id", key.partitionID).Int("events", pw.n).Int("payloads", len(payloads)).Int64("first_event_id", pw.first).Msg("v2: published wake-up")
}
