package v2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// User events (05b-olap-core.md, the event table; Alexander, 2026-12-16). The writer projects every
// USER_EVENT_RECEIVED into v2_olap_event (olap.go, queueBatch): the search columns (key, metadata)
// and the locator of the event's one log row. The list is the runs list's shape: the table's page
// without the tail's events, the tail's events (the namespace's USER_EVENT_RECEIVED rows above the
// writer's checkpoint, projected by readTail) laid in, filtered, sorted and paged in Go, inside the
// one REPEATABLE READ snapshot withTails opens. The header's fields the row does not carry (the
// webhook name, the scope) and the body are read from the log by primary key, one pipelined probe
// per listed event in the chunks still in Postgres, through the ChunkReader for the others. The
// runs an event triggered come from v2_olap_run.triggering_event_id, the tail laid over them.

// eventOf is an event's OLAP row as the API reads it; the header's fields come with readEventHeaders.
func eventOf(e *sqlcv2.V2OlapEvent) *Event {
	return &Event{ID: e.ID, TenantID: e.TenantID, TenantNamespaceID: e.TenantNamespaceID, Key: e.Key, LogID: e.LastEventID, ChunkID: e.ChunkID, AdditionalMetadata: e.AdditionalMetadata}
}

// tailEventOf is a USER_EVENT_RECEIVED row of the tail as the API reads it, from its header (which
// is the whole of what the row would hold, plus the webhook name and the scope).
func tailEventOf(row EventRow, tenantID uuid.UUID) (*Event, error) {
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
		header:                true,
	}, nil
}

// tailEventIDs is every user event any tail holds.
func tailEventIDs(tails []*tail) []uuid.UUID {
	ids := []uuid.UUID{}

	for _, t := range tails {
		for id := range t.events {
			ids = append(ids, id)
		}
	}

	return ids
}

// matches is the events filter in Go, for the tail's events (the SQL applies the same to the
// table's); the run filters look at the runs the tail created for the event, independently as v1.
func (o ListEventsOpts) matches(ev *Event, tails []*tail) bool {
	from, to := bounds(o.Since, o.Until)

	if compareUUID(ev.ID, from) < 0 || compareUUID(ev.ID, to) >= 0 {
		return false
	}

	if len(o.Keys) > 0 && !slices.Contains(o.Keys, ev.Key) {
		return false
	}

	if len(o.EventIDs) > 0 && !slices.Contains(o.EventIDs, ev.ID) {
		return false
	}

	if !metadataMatches(ev.AdditionalMetadata, o.AdditionalMetadata, false) {
		return false
	}

	if len(o.RunTaskVersionIDs) == 0 && len(o.RunStatuses) == 0 {
		return true
	}

	versionOK, statusOK := len(o.RunTaskVersionIDs) == 0, len(o.RunStatuses) == 0

	for _, t := range tails {
		for _, tt := range t.topics {
			if tt.created == nil || tt.created.TriggeringEventID == nil || *tt.created.TriggeringEventID != ev.ID {
				continue
			}

			row := tt.apply(nil)

			if slices.Contains(o.RunTaskVersionIDs, row.TaskVersionID) {
				versionOK = true
			}

			if slices.Contains(o.RunStatuses, row.Status) {
				statusOK = true
			}
		}
	}

	return versionOK && statusOK
}

func (r *olapRepository) ListEvents(ctx context.Context, tenantID uuid.UUID, opts ListEventsOpts) ([]*Event, int64, error) {
	var (
		out   []*Event
		total int64
	)

	if opts.Offset < 0 {
		opts.Offset = 0
	}

	if opts.Limit <= 0 {
		opts.Limit = 50
	}

	err := r.withTails(ctx, tenantID, func(tx pgx.Tx, tails []*tail, namespaceIDs []int64) error {
		from, to := bounds(opts.Since, opts.Until)
		var metadata []byte

		if len(opts.AdditionalMetadata) > 0 {
			metadata, _ = json.Marshal(opts.AdditionalMetadata)
		}

		// the table's page, offset + limit deep because the tail's events interleave anywhere above
		// it; the tail's events are excluded here (a row the writer committed after the cursor's
		// checkpoint is in both) and merged below
		params := sqlcv2.ListOLAPEventsParams{
			TenantNamespaceIds: namespaceIDs,
			TenantID:           tenantID,
			IDFrom:             from,
			IDTo:               to,
			Keys:               nullStrings(opts.Keys),
			EventIds:           nullUUIDs(opts.EventIDs),
			Metadata:           metadata,
			RunTaskVersionIds:  nullUUIDs(opts.RunTaskVersionIDs),
			RunStatuses:        nullStatuses(opts.RunStatuses),
			ExcludeIds:         tailEventIDs(tails),
			RowLimit:           opts.Offset + opts.Limit,
		}

		rows, err := r.queries.ListOLAPEvents(ctx, tx, params)

		if err != nil {
			return fmt.Errorf("could not list events: %w", err)
		}

		// the total (capped as v1's): the same filters, the tail's events excluded too, which the cap
		// keeps cheap, so each tail event the filter keeps is one more
		if total, err = r.queries.CountOLAPEvents(ctx, tx, sqlcv2.CountOLAPEventsParams{
			TenantNamespaceIds: params.TenantNamespaceIds,
			TenantID:           params.TenantID,
			IDFrom:             params.IDFrom,
			IDTo:               params.IDTo,
			Keys:               params.Keys,
			EventIds:           params.EventIds,
			Metadata:           params.Metadata,
			RunTaskVersionIds:  params.RunTaskVersionIds,
			RunStatuses:        params.RunStatuses,
			ExcludeIds:         params.ExcludeIds,
		}); err != nil {
			return fmt.Errorf("could not count events: %w", err)
		}

		merged := make([]*Event, 0, len(rows))

		for _, row := range rows {
			merged = append(merged, eventOf(row))
		}

		for _, t := range tails {
			for _, ev := range t.events {
				if opts.matches(ev, tails) {
					merged = append(merged, ev)
					total++
				}
			}
		}

		total = min(total, countCap)

		sort.Slice(merged, func(i, j int) bool { return compareUUID(merged[i].ID, merged[j].ID) > 0 })
		out = page(merged, opts.Offset, opts.Limit)

		// the page's runs, headers and bodies, last: a chunk gone meanwhile ends the transaction,
		// with the rows in hand
		return r.fillEvents(ctx, tx, tenantID, tails, out, opts.Payloads)
	})

	if out == nil {
		out = []*Event{}
	}

	return out, total, err
}

// GetEvent is the event's row by primary key, filled from the log; an event the writer has not
// projected yet (listed from the tail a moment ago) is looked for in the tail, the row read again
// in the tail's snapshot (the writer can insert the row and move its checkpoint between the two
// reads, Codex 2026-12-16).
func (r *olapRepository) GetEvent(ctx context.Context, tenantID, id uuid.UUID, payload bool) (*Event, error) {
	row, err := r.queries.GetOLAPEvent(ctx, r.pool, sqlcv2.GetOLAPEventParams{ID: id, TenantID: tenantID})

	if err == nil {
		ev := eventOf(row)

		if err := r.fillEvents(ctx, r.pool, tenantID, nil, []*Event{ev}, payload); err != nil {
			return nil, err
		}

		return ev, nil
	}

	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("could not read event %s: %w", id, err)
	}

	var ev *Event

	err = r.withTails(ctx, tenantID, func(tx pgx.Tx, tails []*tail, namespaceIDs []int64) error {
		for _, t := range tails {
			if te, ok := t.events[id]; ok {
				ev = te
			}
		}

		if ev == nil {
			row, err := r.queries.GetOLAPEvent(ctx, tx, sqlcv2.GetOLAPEventParams{ID: id, TenantID: tenantID})

			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}

			if err != nil {
				return fmt.Errorf("could not read event %s: %w", id, err)
			}

			ev = eventOf(row)
		}

		return r.fillEvents(ctx, tx, tenantID, tails, []*Event{ev}, payload)
	})

	if err != nil {
		return nil, err
	}

	return ev, nil
}

// ListEventKeys is the distinct keys of the tenant's last day of user events (v1's window), from the
// table through the key index and from the tail.
func (r *olapRepository) ListEventKeys(ctx context.Context, tenantID uuid.UUID) ([]string, error) {
	from := uuidv7LowerBound(time.Now().Add(-24 * time.Hour))
	var out []string

	err := r.withTails(ctx, tenantID, func(tx pgx.Tx, tails []*tail, namespaceIDs []int64) error {
		var keys []string

		// one skip scan of (tenant_namespace_id, key, id) per namespace of the tenant
		for _, t := range tails {
			nsKeys, err := r.queries.ListOLAPEventKeys(ctx, tx, sqlcv2.ListOLAPEventKeysParams{TenantNamespaceID: t.ns.ID, TenantID: tenantID, IDFrom: from})

			if err != nil {
				return fmt.Errorf("could not list the event keys: %w", err)
			}

			for _, k := range nsKeys {
				if !slices.Contains(keys, k) {
					keys = append(keys, k)
				}
			}
		}

		for _, t := range tails {
			for _, ev := range t.events {
				if ev.Key != "" && compareUUID(ev.ID, from) >= 0 && !slices.Contains(keys, ev.Key) {
					keys = append(keys, ev.Key)
				}
			}
		}

		sort.Strings(keys)
		out = keys

		return nil
	})

	if out == nil {
		out = []string{}
	}

	return out, err
}

// fillEvents adds the runs each event triggered (id and status) from the run table with the tail
// laid over (a run created in the tail, a status the tail moved), then the header's fields and, when
// asked, the body from the log.
func (r *olapRepository) fillEvents(ctx context.Context, db sqlcv2.DBTX, tenantID uuid.UUID, tails []*tail, events []*Event, payload bool) error {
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

	rows, err := r.queries.ListOLAPRunsByTriggeringEvents(ctx, db, sqlcv2.ListOLAPRunsByTriggeringEventsParams{EventIds: ids, TenantID: tenantID})

	if err != nil {
		return fmt.Errorf("could not list the events' runs: %w", err)
	}

	runs := make(map[uuid.UUID]*RunRow, len(rows))

	for _, row := range rows {
		runs[row.ID] = &RunRow{ID: row.ID, TriggeringEventID: row.TriggeringEventID, Status: row.Status, LastEventID: row.LastEventID}
	}

	// the tail: the rows above with the tail laid over by the pointer rule, and the runs created in
	// the tail with one of the events as trigger
	for _, t := range tails {
		for id, tt := range t.topics {
			if row, ok := runs[id]; ok {
				runs[id] = tt.apply(row)
			} else if tt.created != nil && tt.created.TriggeringEventID != nil {
				if _, ok := byID[*tt.created.TriggeringEventID]; ok {
					runs[id] = tt.apply(nil)
				}
			}
		}
	}

	runIDs := make([]uuid.UUID, 0, len(runs))

	for id := range runs {
		runIDs = append(runIDs, id)
	}

	sort.Slice(runIDs, func(i, j int) bool { return compareUUID(runIDs[i], runIDs[j]) < 0 })

	for _, id := range runIDs {
		row := runs[id]
		byID[*row.TriggeringEventID].Runs = append(byID[*row.TriggeringEventID].Runs, TriggeredRun{ID: row.ID, Status: row.Status})
	}

	return r.readEventHeaders(ctx, db, events, payload)
}

// readEventHeaders reads each event's log row by primary key: the header's fields an OLAP row does
// not carry (the webhook name, the scope), and the body when asked. The chunks still in Postgres
// are read in one pipelined batch on db, one statement per chunk and namespace (the header alone
// when no body is asked for; a tail event has its header already); the others go through the
// ChunkReader, which on this base answers ErrChunkOffloaded, so such an event lists with what its
// row holds.
func (r *olapRepository) readEventHeaders(ctx context.Context, db sqlcv2.DBTX, events []*Event, payload bool) error {
	var chunkIDs []int64

	for _, ev := range events {
		if payload || !ev.header {
			chunkIDs = append(chunkIDs, ev.ChunkID)
		}
	}

	if len(chunkIDs) == 0 {
		return nil
	}

	slices.Sort(chunkIDs)
	chunkRows, err := r.queries.ListChunks(ctx, db, slices.Compact(chunkIDs))

	if err != nil {
		return fmt.Errorf("could not list the events' chunks: %w", err)
	}

	chunks := make(map[int64]Chunk, len(chunkRows))

	for _, c := range chunkRows {
		chunks[c.ID] = chunkOf(c.ID, c.PartitionID, c.State, c.OpenedAt, c.ClosedAt)
	}

	fill := func(ev *Event, hdr, body []byte) {
		var h UserEventHeader

		if json.Unmarshal(hdr, &h) == nil {
			ev.AdditionalMetadata = h.AdditionalMetadata
			ev.TriggeringWebhookName = h.TriggeringWebhookName
			ev.Scope = h.Scope
			ev.header = true
		}

		if payload {
			ev.Payload = body
		}
	}

	// the retained chunks: one statement per (chunk, namespace) with every event of the page in it
	type group struct {
		chunk, ns int64
	}

	groups := make(map[group][]*Event)
	var order []group
	var cold []*Event

	for _, ev := range events {
		if !payload && ev.header {
			continue
		}

		if chunk, ok := chunks[ev.ChunkID]; !ok || !chunk.Retained() {
			cold = append(cold, ev)
			continue
		}

		g := group{ev.ChunkID, ev.TenantNamespaceID}

		if _, ok := groups[g]; !ok {
			order = append(order, g)
		}

		groups[g] = append(groups[g], ev)
	}

	if len(order) > 0 {
		p := NewPipeline()
		results := make([]*sqlcv2.ReadEventRowsBatchResults, len(order))

		for i, g := range order {
			evs := groups[g]
			topics := make([]uuid.UUID, len(evs))
			ids := make([]int64, len(evs))

			for k, ev := range evs {
				topics[k], ids[k] = ev.ID, ev.LogID
			}

			results[i] = r.queries.ReadEventRows(ctx, p.Chunk(g.chunk), []sqlcv2.ReadEventRowsParams{{WithBody: payload, TenantNamespaceID: g.ns, TopicIds: topics, Ids: ids}})
		}

		if err := p.Send(ctx, db); err != nil {
			return err
		}

		var readErr error

		for i, g := range order {
			byTopic := make(map[uuid.UUID]*Event, len(groups[g]))

			for _, ev := range groups[g] {
				byTopic[ev.ID] = ev
			}

			results[i].Query(func(_ int, rows []*sqlcv2.ReadEventRowsRow, err error) {
				if err != nil {
					// a chunk dropped since the chunk list was read: its events' log rows are not retained
					if !isChunkGone(err) && readErr == nil {
						readErr = err
					}

					return
				}

				for _, row := range rows {
					if ev, ok := byTopic[row.TopicID]; ok {
						fill(ev, row.Header, row.Body)
					}
				}
			})
		}

		if err := p.Close(); err != nil && !isChunkGone(err) && readErr == nil {
			readErr = err
		}

		if readErr != nil {
			return readErr
		}
	}

	if len(cold) == 0 {
		return nil
	}

	// the chunks not in Postgres: through the reader (a chunk unknown to the chunk table is treated
	// as gone), in parallel; the reader touches no connection of db
	reader := r.chunkReader(r.pool)
	errs := make([]error, len(cold))

	if err := r.parallel(ctx, len(cold), func(ctx context.Context, i int) error {
		ev := cold[i]
		chunk, ok := chunks[ev.ChunkID]

		if !ok {
			chunk = Chunk{ID: ev.ChunkID, PartitionID: chunkPartition(ev.ChunkID), State: sqlcv2.V2ChunkStateEXPIRED}
		}

		row, err := reader.ReadEvent(ctx, chunk, ev.TenantNamespaceID, ev.ID, ev.LogID)

		if err != nil {
			errs[i] = err
			return nil
		}

		if row != nil {
			hdr, _ := HeaderOf(row.Payload)
			body, _ := BodyOf(row.Payload)
			fill(ev, hdr, body)
		}

		return nil
	}); err != nil {
		return err
	}

	for i, err := range errs {
		if err != nil && !IsChunkOffloaded(err) {
			return err
		} else if err != nil {
			r.noteOffloaded(cold[i].ChunkID, "the events' headers and bodies")
		}
	}

	return nil
}

// parallel runs fn(i) for i in [0, n), chunkParallelism at a time; the first error cancels the rest.
func (r *olapRepository) parallel(ctx context.Context, n int, fn func(ctx context.Context, i int) error) error {
	chunks := make([]Chunk, n)

	return r.eachChunk(ctx, chunks, func(ctx context.Context, i int, _ Chunk) error { return fn(ctx, i) })
}
