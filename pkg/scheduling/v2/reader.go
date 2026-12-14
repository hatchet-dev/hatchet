package v2

import (
	"context"
	"errors"
	"slices"
	"sync"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// nsState is one namespace's cursor bookkeeping under the safe rule of the event-sourced scheduler
// design (3.3, rev 6), ported from the tail POC's cmd/nskey (nsState, validated in B3). There is no
// dense fast path: a namespace's ids are sparse (its rows interleave with every other namespace's
// on the partition sequence), so applied passes readPos only through the snapshot rule.
//
// Positions:
//   - readPos: the largest id any read, or any wake-up, of the namespace has returned. New-row
//     reads start here.
//   - applied: every committed event of the namespace with id <= applied has been returned. It
//     advances once a snapshot taken before a re-read of (applied, readPos] has xmin >= the xid the
//     reader assigned itself after the read that produced readPos: every transaction that could
//     hold an id in the window had a lower xid and has ended, so whatever it committed was visible
//     to the re-read, and the rest of the window is rolled-back ids or other namespaces' rows.
type nsState struct {
	applied int64
	readPos int64
	seen    map[int64]struct{} // ids in (applied, readPos] that were returned
	pending []pendingRead
	// horizon is the snapshot's last_value while the namespace is catching up to it, zero once
	// reached: the namespace's log can end below it (its last event is older, or in flight), and
	// then the rest of the way is confirmed by the same rule
	horizon int64
}

// pendingRead is a read that moved readPos to m: the window below m clears once a clearing
// snapshot's xmin reaches bound.
type pendingRead struct {
	m     int64
	bound uint64
}

// live reports whether the namespace has confirmed every committed event up to its horizon.
func (st *nsState) live() bool { return st.horizon == 0 }

// advance clears pending bounds in order under the clearing snapshot taken BEFORE this poll's
// re-read (the POC's nsState.advance): xmin >= bound means every transaction in flight at the read
// has ended and its rows were in the re-read, so the namespace's rows in (applied, m] are all seen.
func (st *nsState) advance(xmin uint64) {
	i := 0

	for ; i < len(st.pending); i++ {
		p := st.pending[i]

		if p.m <= st.applied {
			continue
		}

		if xmin < p.bound {
			break
		}

		st.applied = p.m

		for id := range st.seen {
			if id <= p.m {
				delete(st.seen, id)
			}
		}
	}

	st.pending = append(st.pending[:0], st.pending[i:]...)

	if st.horizon > 0 && st.applied >= st.horizon {
		st.horizon = 0
	}
}

// reader is the owner's reader over the namespaces it serves on one partition (the POC's nsReader):
// one batched poll for all of them, each with its own cursor. The rows a wake-up carries go through
// observe: they count as read, so the backstop does not return them again, and a lost wake-up shows
// as a window the next poll re-reads. The partition's input goroutine polls and observes; the
// ownership tick adds namespaces placed since the claim and reads the positions, hence the lock.
type reader struct {
	mu sync.Mutex

	page int32
	// chunks are the chunk tables the next poll reads, from the previous poll
	chunks []int64
	ns     map[int64]*nsState
	// order is the namespaces in the order their reads are queued, the same every poll
	order []int64
}

func newReader(page int32, chunks []int64) *reader {
	return &reader{page: page, chunks: chunks, ns: make(map[int64]*nsState)}
}

// add starts a namespace's cursor at start, catching up to horizon. A namespace already read is
// left as it is.
func (r *reader) add(tenantNamespaceID, start, horizon int64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, ok := r.ns[tenantNamespaceID]; ok {
		return
	}

	r.ns[tenantNamespaceID] = &nsState{applied: start, readPos: start, seen: make(map[int64]struct{}), horizon: horizon}
	r.order = append(r.order, tenantNamespaceID)
}

// remove forgets a namespace: its cursor is gone, the next poll does not read it.
func (r *reader) remove(tenantNamespaceID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.ns, tenantNamespaceID)
	r.order = slices.DeleteFunc(r.order, func(id int64) bool { return id == tenantNamespaceID })
}

// extend adds chunk tables to the next polls' reads: the ones a cursor added below the current list
// may still have rows in. retain drops them again once no window needs them.
func (r *reader) extend(chunks []int64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, id := range chunks {
		if !slices.Contains(r.chunks, id) {
			r.chunks = append(r.chunks, id)
		}
	}

	slices.Sort(r.chunks)
}

// allLive reports whether every namespace has reached its horizon.
func (r *reader) allLive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, st := range r.ns {
		if !st.live() {
			return false
		}
	}

	return true
}

// positions returns every namespace's applied position.
func (r *reader) positions() map[int64]int64 {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make(map[int64]int64, len(r.ns))

	for id, st := range r.ns {
		out[id] = st.applied
	}

	return out
}

// observe takes the rows a wake-up delivered and returns, by namespace, the ones no read has
// returned yet. A row of a namespace this reader does not serve is another owner's (or one placed
// since the last tick, which the next tick adds and the cursor read then covers) and is dropped; so
// is a row of a namespace still catching up, which its cursor read returns in order (a wake-up
// above the horizon would turn the pages below it into one wide re-read). A wake-up row moves
// readPos but appends no pending bound (no xid was taken): the next poll re-reads (applied, readPos]
// and its bound covers it.
func (r *reader) observe(rows []repov2.EventRow) map[int64][]repov2.EventRow {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make(map[int64][]repov2.EventRow)

	for _, row := range rows {
		st, ok := r.ns[row.TenantNamespaceID]

		if !ok || !st.live() || row.ID <= st.applied {
			continue
		}

		if _, ok := st.seen[row.ID]; ok {
			continue
		}

		st.seen[row.ID] = struct{}{}
		out[row.TenantNamespaceID] = append(out[row.TenantNamespaceID], row)

		if row.ID > st.readPos {
			st.readPos = row.ID
		}
	}

	return out
}

// poll runs one batched read of every namespace that is accepting rows and returns, by namespace,
// the rows not returned before, in id order. A namespace that is not accepting is left out
// entirely, its positions untouched: nothing of it was re-read, so nothing of it may clear.
//
// Statement order inside the batch is the whole correctness argument (POC A, B3):
//
//	[1] S := pg_current_snapshot()        taken BEFORE the reads of this poll
//	per namespace N, in order:
//	  [2] re-read of (applied_N, readPos_N] when not empty
//	  [3] new rows: tenant_namespace_id = N AND id > readPos_N, one page, over the open and closing chunks
//	[4] X := pg_current_xact_id()         taken AFTER the reads
//
// A read that moves readPos_N to M is pending with X: every transaction in flight at the read (and
// so able to hold an id below M) had an xid below X. A later poll clears the pending read when its
// S.xmin >= X: those transactions have all ended, and because S precedes that poll's re-read,
// whatever they committed is visible to it.
func (r *reader) poll(ctx context.Context, repo repov2.SchedulerRepository, partitionID int16, accepting func(tenantNamespaceID int64) bool) (map[int64][]repov2.EventRow, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	read := slices.DeleteFunc(slices.Clone(r.order), func(id int64) bool { return !accepting(id) })
	cursors := make([]repov2.NamespaceCursor, 0, len(read))

	for _, id := range read {
		st := r.ns[id]
		cursors = append(cursors, repov2.NamespaceCursor{TenantNamespaceID: id, Applied: st.applied, ReadPos: st.readPos})
	}

	res, err := repo.PollNamespaces(ctx, partitionID, r.chunks, cursors, r.page)

	// retention dropped a chunk this reader still listed, whose rows it read long ago: the next
	// poll reads no chunk and takes the partition's current list, and the cursors stay as they are
	if errors.Is(err, repov2.ErrChunkGone) {
		r.chunks = nil
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	out := make(map[int64][]repov2.EventRow)

	for _, id := range read {
		st := r.ns[id]
		rows := res.Rows[id]
		var got []repov2.EventRow

		if rows != nil {
			for _, row := range rows.Range {
				if _, ok := st.seen[row.ID]; ok {
					continue
				}

				st.seen[row.ID] = struct{}{}
				got = append(got, row)
			}

			for _, row := range rows.New {
				if row.ID > st.readPos {
					st.readPos = row.ID
				}

				if _, ok := st.seen[row.ID]; ok {
					continue
				}

				st.seen[row.ID] = struct{}{}
				got = append(got, row)
			}
		}

		// catching up and the namespace's log ended below the horizon: every id up to it is
		// another namespace's, rolled back or in flight at the snapshot, and clears by the same rule
		if st.horizon > 0 && len(r.chunks) > 0 && (rows == nil || len(rows.New) < int(r.page)) && st.readPos < st.horizon {
			st.readPos = st.horizon
		}

		st.advance(res.Xmin)

		// a read, a wake-up or the horizon moved readPos: bound the transactions that may hold an
		// id below it. Wake-up rows were committed before the batch ran, so the writers of any id
		// below theirs took an xid before this bound too.
		if st.readPos > st.applied && (len(st.pending) == 0 || st.readPos > st.pending[len(st.pending)-1].m) {
			st.pending = append(st.pending, pendingRead{m: st.readPos, bound: res.Bound})
		}

		if len(got) > 0 {
			out[id] = got
		}
	}

	r.retain(res)

	return out, nil
}

// retain replaces the chunk list with the poll's, keeping a chunk that left it (sealed) while this
// poll still returned rows from it or a namespace's window is not empty: a sealed chunk's rows are
// all committed, but a cursor may not have read them yet.
func (r *reader) retain(res *repov2.PollResult) {
	if len(res.Chunks) == 0 {
		return
	}

	chunks := res.Chunks

	for _, old := range r.chunks {
		if slices.Contains(chunks, old) {
			continue
		}

		keep := false

		for _, nr := range res.Rows {
			if slices.ContainsFunc(nr.New, func(row repov2.EventRow) bool { return row.ChunkID == old }) ||
				slices.ContainsFunc(nr.Range, func(row repov2.EventRow) bool { return row.ChunkID == old }) {
				keep = true
				break
			}
		}

		for _, st := range r.ns {
			if st.applied < st.readPos {
				keep = true
				break
			}
		}

		if keep {
			chunks = append(chunks, old)
		}
	}

	slices.Sort(chunks)
	r.chunks = chunks
}
