package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// User events from the log (05b-olap-core.md, events from the log; Alexander, 2026-12-14). A user
// event is one USER_EVENT_RECEIVED row whose topic is the event's own UUIDv7 id, so a namespace's user
// events are in time order along the chunk tables' primary key (tenant_namespace_id, topic_id, id),
// and since / until are bounds on topic_id. The list walks the chunks whose time window overlaps the
// request, newest first, a few at a time in parallel (one backward range scan per namespace and
// chunk, the key and metadata filters applied to the header in SQL), merges by id in Go and stops
// fetching older chunks once the page is full; the total walks on, counting, until the window's end
// or the cap. A chunk the reader cannot serve (ErrChunkOffloaded) is the boundary: the page is
// truncated there, which the v1 response shape cannot say, so it is logged once. The GET names its
// candidate chunks from the id's time and probes them in parallel. The runs an event triggered come
// from v2_olap_run.triggering_event_id.

// userEventWork is one read of the walk: one namespace's range in one chunk.
type userEventWork struct {
	ns    Namespace
	chunk Chunk
}

// tenantWork is the (namespace, chunk) pairs of a tenant whose chunk may hold an event written since
// a time, newest first: the open chunks, then by the time they closed. Every namespace of the tenant,
// whatever its state: a paused namespace's log is still its history.
func (r *olapRepository) tenantWork(ctx context.Context, tenantID uuid.UUID, since time.Time) ([]Namespace, []userEventWork, error) {
	rows, err := r.queries.ListAllTenantNamespaces(ctx, r.pool, tenantID)

	if err != nil {
		return nil, nil, fmt.Errorf("could not list the tenant's namespaces: %w", err)
	}

	namespaces := make([]Namespace, 0, len(rows))
	var partitions []int16

	for _, row := range rows {
		namespaces = append(namespaces, Namespace{ID: row.ID.Int64, TenantID: tenantID, Namespace: row.Namespace, PartitionID: row.PartitionID})

		if !slices.Contains(partitions, row.PartitionID) {
			partitions = append(partitions, row.PartitionID)
		}
	}

	if len(partitions) == 0 {
		return namespaces, nil, nil
	}

	chunks, err := r.queries.ListChunksOfPartitionsSince(ctx, r.pool, sqlcv2.ListChunksOfPartitionsSinceParams{PartitionIds: partitions, Since: pgtype.Timestamptz{Time: since.Add(-chunkSlack), Valid: true}})

	if err != nil {
		return nil, nil, fmt.Errorf("could not list the tenant's chunks: %w", err)
	}

	var work []userEventWork

	for _, c := range chunks {
		chunk := chunkOf(c.ID, c.PartitionID, c.State, c.OpenedAt, c.ClosedAt)

		for _, ns := range namespaces {
			if ns.PartitionID == chunk.PartitionID {
				work = append(work, userEventWork{ns: ns, chunk: chunk})
			}
		}
	}

	sortWorkNewestFirst(work)

	return namespaces, work, nil
}

// sortWorkNewestFirst orders the reads by the time their chunk stopped taking writes (open chunks
// first), then by chunk id, so a walk meets the newest events first and the retention boundary last.
func sortWorkNewestFirst(work []userEventWork) {
	sort.SliceStable(work, func(i, j int) bool {
		a, b := work[i].chunk, work[j].chunk

		switch {
		case a.ClosedAt == nil && b.ClosedAt != nil:
			return true
		case a.ClosedAt != nil && b.ClosedAt == nil:
			return false
		case a.ClosedAt != nil && b.ClosedAt != nil && !a.ClosedAt.Equal(*b.ClosedAt):
			return a.ClosedAt.After(*b.ClosedAt)
		}

		return a.ID > b.ID
	})
}

// walkUserEvents is the optimistic fetch: the reads newest first, parallelism at a time, each a
// range read of at most need rows (while the page can still change) and, when counting, a capped
// count. The page is full once need events are in hand and the next unread chunk closed before the
// need-th event's time (no older chunk can interleave above it). The first read the reader refuses
// (ErrChunkOffloaded) truncates the walk: nothing older is served, and truncated says so.
func (r *olapRepository) walkUserEvents(ctx context.Context, reader ChunkReader, work []userEventWork, q UserEventQuery, need int, count bool) (events []EventRow, total int64, truncated bool, err error) {
	now := time.Now()
	n := max(r.chunkParallelism, 1)
	pageFull := need <= 0

	for start := 0; start < len(work); start += n {
		batch := work[start:min(start+n, len(work))]
		rows := make([][]EventRow, len(batch))
		counts := make([]int64, len(batch))
		errs := make([]error, len(batch))
		readPage, remaining := !pageFull, countCap-total

		err := r.parallel(ctx, len(batch), func(ctx context.Context, i int) error {
			w := batch[i]

			if readPage {
				pq := q
				pq.Limit = need
				rows[i], errs[i] = reader.ReadUserEvents(ctx, w.chunk, w.ns.ID, pq)

				if errs[i] != nil {
					return nil
				}
			}

			if count && remaining > 0 {
				cq := q
				cq.Limit = int(remaining)
				counts[i], errs[i] = reader.CountUserEvents(ctx, w.chunk, w.ns.ID, cq)
			}

			return nil
		})

		if err != nil {
			return nil, 0, false, err
		}

		for i := range batch {
			if errs[i] != nil {
				if IsChunkOffloaded(errs[i]) {
					truncated = true
					break
				}

				return nil, 0, false, errs[i]
			}

			events = append(events, rows[i]...)
			total += counts[i]
		}

		total = min(total, countCap)

		if truncated {
			break
		}

		if !pageFull && len(events) >= need {
			sortEventsNewestFirst(events)
			at := uuidv7Time(events[need-1].TopicID)

			if next := start + len(batch); next >= len(work) {
				pageFull = true
			} else if _, to, known := work[next].chunk.window(now); known && to.Before(at) {
				pageFull = true
			}
		}

		if pageFull && (!count || total >= countCap) {
			break
		}
	}

	sortEventsNewestFirst(events)

	return events, total, truncated, nil
}

func sortEventsNewestFirst(events []EventRow) {
	sort.Slice(events, func(i, j int) bool { return compareUUID(events[i].TopicID, events[j].TopicID) > 0 })
}

// parallel runs fn(i) for i in [0, n), chunkParallelism at a time; the first error cancels the rest.
func (r *olapRepository) parallel(ctx context.Context, n int, fn func(ctx context.Context, i int) error) error {
	chunks := make([]Chunk, n)

	return r.eachChunk(ctx, chunks, func(ctx context.Context, i int, _ Chunk) error { return fn(ctx, i) })
}

// eventOf is a USER_EVENT_RECEIVED row as the API reads it, from its header.
func eventOf(row EventRow, tenantID uuid.UUID) (*Event, error) {
	var h UserEventHeader

	if err := json.Unmarshal(row.Header, &h); err != nil {
		return nil, fmt.Errorf("event %d: bad USER_EVENT_RECEIVED header: %w", row.ID, err)
	}

	return &Event{
		ID:                    row.TopicID,
		TenantID:              tenantID,
		TenantNamespaceID:     row.TenantNamespaceID,
		Key:                   h.Key,
		LogID:                 row.ID,
		ChunkID:               row.ChunkID,
		AdditionalMetadata:    h.AdditionalMetadata,
		TriggeringWebhookName: h.TriggeringWebhookName,
		Scope:                 h.Scope,
	}, nil
}

func (r *olapRepository) ListEvents(ctx context.Context, tenantID uuid.UUID, opts ListEventsOpts) ([]*Event, int64, error) {
	if opts.Offset < 0 {
		opts.Offset = 0
	}

	if opts.Limit <= 0 {
		opts.Limit = 50
	}

	from, to := bounds(opts.Since, opts.Until)
	q := UserEventQuery{From: from, To: to, EventIDs: opts.EventIDs, Keys: opts.Keys}

	if len(opts.AdditionalMetadata) > 0 {
		q.Metadata, _ = json.Marshal(opts.AdditionalMetadata)
	}

	// the run filters: the events whose triggered runs match, from the run table, one id set per
	// filter as v1 applies them (independently), intersected with each other and with event_ids. A
	// run's id is above its event's; the window's end is widened for a run created just after it.
	if len(opts.RunTaskVersionIDs) > 0 || len(opts.RunStatuses) > 0 {
		runTo := to

		if opts.Until != nil {
			runTo = uuidv7LowerBound(opts.Until.Add(chunkSlack))
		}

		filters := []sqlcv2.ListTriggeringEventIDsParams{}

		if len(opts.RunTaskVersionIDs) > 0 {
			filters = append(filters, sqlcv2.ListTriggeringEventIDsParams{TaskVersionIds: opts.RunTaskVersionIDs})
		}

		if len(opts.RunStatuses) > 0 {
			filters = append(filters, sqlcv2.ListTriggeringEventIDsParams{Statuses: nullStatuses(opts.RunStatuses)})
		}

		for _, f := range filters {
			f.TenantID, f.IDFrom, f.IDTo, f.RowLimit = tenantID, from, runTo, countCap
			ids, err := r.queries.ListTriggeringEventIDs(ctx, r.pool, f)

			if err != nil {
				return nil, 0, fmt.Errorf("could not list the events' runs: %w", err)
			}

			set := make([]uuid.UUID, 0, len(ids))

			for _, id := range ids {
				if id != nil && (len(q.EventIDs) == 0 || slices.Contains(q.EventIDs, *id)) {
					set = append(set, *id)
				}
			}

			if len(set) == 0 {
				return []*Event{}, 0, nil
			}

			q.EventIDs = set
		}
	}

	_, work, err := r.tenantWork(ctx, tenantID, opts.Since)

	if err != nil {
		return nil, 0, err
	}

	work = slices.DeleteFunc(work, func(w userEventWork) bool { return !w.chunk.overlaps(uuidv7Time(from), uuidv7Time(to), time.Now()) })

	reader := r.chunkReader(r.pool)
	rows, total, truncated, err := r.walkUserEvents(ctx, reader, work, q, int(opts.Offset+opts.Limit), true)

	if err != nil {
		return nil, 0, err
	}

	if truncated {
		r.noteOffloaded(0, "the events list")
	}

	out := make([]*Event, 0, opts.Limit)

	for _, row := range page(rows, opts.Offset, opts.Limit) {
		ev, err := eventOf(row, tenantID)

		if err != nil {
			return nil, 0, err
		}

		out = append(out, ev)
	}

	if err := r.fillRuns(ctx, tenantID, out); err != nil {
		return nil, 0, err
	}

	if opts.Payloads {
		if err := r.readBodies(ctx, reader, work, out); err != nil {
			return nil, 0, err
		}
	}

	return out, total, nil
}

func (r *olapRepository) GetEvent(ctx context.Context, tenantID, id uuid.UUID, payload bool) (*Event, error) {
	at := uuidv7Time(id)
	// the chunks of the tenant's partitions around the id's time: those whose window holds it,
	// widened by one chunk either side within each partition
	_, work, err := r.tenantWork(ctx, tenantID, at.Add(-time.Hour))

	if err != nil {
		return nil, err
	}

	now := time.Now()
	keep := make(map[int64]bool)
	var chunks []Chunk

	for _, w := range work {
		if len(chunks) == 0 || chunks[len(chunks)-1].ID != w.chunk.ID {
			chunks = append(chunks, w.chunk)
		}
	}

	// by partition, newest first: the neighbours of a candidate are the partition's own
	byPartition := make(map[int16][]Chunk)

	for _, c := range chunks {
		byPartition[c.PartitionID] = append(byPartition[c.PartitionID], c)
	}

	for _, pc := range byPartition {
		for i, c := range pc {
			if !c.overlaps(at, at.Add(time.Millisecond), now) {
				continue
			}

			keep[c.ID] = true

			for _, j := range []int{i - 1, i + 1} {
				if j >= 0 && j < len(pc) {
					keep[pc[j].ID] = true
				}
			}
		}
	}

	work = slices.DeleteFunc(work, func(w userEventWork) bool { return !keep[w.chunk.ID] })

	found := make([]*LogEvent, len(work))
	errs := make([]error, len(work))
	reader := r.chunkReader(r.pool)

	if err := r.parallel(ctx, len(work), func(ctx context.Context, i int) error {
		events, err := reader.ReadTopic(ctx, work[i].chunk, work[i].ns.ID, id)

		if err != nil {
			errs[i] = err
			return nil
		}

		for _, ev := range events {
			if ev.Kind == EventKindUserEventReceived {
				e := ev
				found[i] = &e
			}
		}

		return nil
	}); err != nil {
		return nil, err
	}

	for i := range work {
		if errs[i] != nil {
			if IsChunkOffloaded(errs[i]) {
				r.noteOffloaded(work[i].chunk.ID, "the event GET")
				continue
			}

			return nil, errs[i]
		}

		if found[i] == nil {
			continue
		}

		hdr, err := HeaderOf(found[i].Payload)

		if err != nil {
			return nil, fmt.Errorf("event %d: %w", found[i].ID, err)
		}

		ev, err := eventOf(EventRow{ID: found[i].ID, TenantNamespaceID: work[i].ns.ID, TopicID: id, Kind: found[i].Kind, InsertedAt: found[i].InsertedAt, Header: hdr, ChunkID: found[i].ChunkID}, tenantID)

		if err != nil {
			return nil, err
		}

		if payload {
			ev.Payload, _ = BodyOf(found[i].Payload)
		}

		if err := r.fillRuns(ctx, tenantID, []*Event{ev}); err != nil {
			return nil, err
		}

		return ev, nil
	}

	return nil, nil
}

// ListEventKeys is the distinct keys of the tenant's newest user events, at most countCap of them
// (the dropdown's list; bounded as the list's total is).
func (r *olapRepository) ListEventKeys(ctx context.Context, tenantID uuid.UUID) ([]string, error) {
	_, work, err := r.tenantWork(ctx, tenantID, time.Time{})

	if err != nil {
		return nil, err
	}

	rows, _, truncated, err := r.walkUserEvents(ctx, r.chunkReader(r.pool), work, UserEventQuery{To: uuid.Max}, countCap, false)

	if err != nil {
		return nil, err
	}

	if truncated {
		r.noteOffloaded(0, "the event keys")
	}

	// the walk reads a page per chunk: the newest countCap of them are the ones that count
	rows = page(rows, 0, countCap)
	keys := make(map[string]bool)

	for _, row := range rows {
		var h UserEventHeader

		if json.Unmarshal(row.Header, &h) == nil && h.Key != "" {
			keys[h.Key] = true
		}
	}

	out := make([]string, 0, len(keys))

	for k := range keys {
		out = append(out, k)
	}

	sort.Strings(out)

	return out, nil
}

// fillRuns adds the runs each event triggered (id and status), from the run table.
func (r *olapRepository) fillRuns(ctx context.Context, tenantID uuid.UUID, events []*Event) error {
	if len(events) == 0 {
		return nil
	}

	ids := make([]uuid.UUID, 0, len(events))
	byID := make(map[uuid.UUID]*Event, len(events))

	for _, ev := range events {
		ids = append(ids, ev.ID)
		byID[ev.ID] = ev
		ev.Runs = []TriggeredRun{}
	}

	rows, err := r.queries.ListOLAPRunsByTriggeringEvents(ctx, r.pool, sqlcv2.ListOLAPRunsByTriggeringEventsParams{EventIds: ids, TenantID: tenantID})

	if err != nil {
		return fmt.Errorf("could not list the events' runs: %w", err)
	}

	for _, row := range rows {
		if ev, ok := byID[*row.TriggeringEventID]; ok {
			ev.Runs = append(ev.Runs, TriggeredRun{ID: row.ID, Status: row.Status})
		}
	}

	return nil
}

// readBodies fills the events' bodies: one ReadEvent by primary key per event through the reader, in
// parallel; an event whose chunk the reader cannot serve keeps none.
func (r *olapRepository) readBodies(ctx context.Context, reader ChunkReader, work []userEventWork, events []*Event) error {
	chunks := make(map[int64]Chunk, len(work))

	for _, w := range work {
		chunks[w.chunk.ID] = w.chunk
	}

	errs := make([]error, len(events))

	if err := r.parallel(ctx, len(events), func(ctx context.Context, i int) error {
		ev := events[i]
		row, err := reader.ReadEvent(ctx, chunks[ev.ChunkID], ev.TenantNamespaceID, ev.ID, ev.LogID)

		if err != nil {
			errs[i] = err
			return nil
		}

		if row != nil {
			ev.Payload, _ = BodyOf(row.Payload)
		}

		return nil
	}); err != nil {
		return err
	}

	for i, err := range errs {
		if err != nil && !IsChunkOffloaded(err) {
			return err
		} else if err != nil {
			r.noteOffloaded(events[i].ChunkID, "the events' bodies")
		}
	}

	return nil
}
