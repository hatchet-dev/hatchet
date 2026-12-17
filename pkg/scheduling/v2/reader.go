package v2

import (
	"context"
	"errors"
	"slices"
	"sync"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// nsState is one namespace's cursor.
//   - readPos: the largest id any read or wake-up has returned; new-row reads start here.
//   - applied: every committed event at or below it has been returned. It moves up to readPos
//     once a snapshot taken before a re-read of (applied, readPos] has an xmin at or past the xid
//     taken after the read that set readPos: every transaction that could hold an id in the
//     window has ended by then, so the re-read saw what it committed.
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

// firstSeen records the row as returned, and reports whether no read or wake-up returned it
// before.
func (st *nsState) firstSeen(id int64) bool {
	if _, ok := st.seen[id]; ok {
		return false
	}

	st.seen[id] = struct{}{}

	return true
}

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

// reader reads the logs of a partition's namespaces in one batched poll, each with its own cursor.
// A wake-up's rows count as read, so a lost wake-up shows as a window the next poll re-reads. The
// lock is for the ownership tick, which adds namespaces and reads positions.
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

// observe returns, by namespace, the wake-up's rows no read has returned yet. A namespace not
// served, or still catching up, gets them from its cursor read instead, in order. A wake-up moves
// readPos but adds no bound: the next poll's re-read covers it.
func (r *reader) observe(rows []repov2.EventRow) map[int64][]repov2.EventRow {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make(map[int64][]repov2.EventRow)

	for _, row := range rows {
		st, ok := r.ns[row.TenantNamespaceID]

		if !ok || !st.live() || row.ID <= st.applied || !st.firstSeen(row.ID) {
			continue
		}

		out[row.TenantNamespaceID] = append(out[row.TenantNamespaceID], row)
		st.readPos = max(st.readPos, row.ID)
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
			for _, row := range rows.New {
				st.readPos = max(st.readPos, row.ID)
			}

			for _, row := range slices.Concat(rows.Range, rows.New) {
				if st.firstSeen(row.ID) {
					got = append(got, row)
				}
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

		inChunk := func(row repov2.EventRow) bool { return row.ChunkID == old }
		keep := false

		for _, nr := range res.Rows {
			keep = keep || slices.ContainsFunc(nr.New, inChunk) || slices.ContainsFunc(nr.Range, inChunk)
		}

		for _, st := range r.ns {
			keep = keep || st.applied < st.readPos
		}

		if keep {
			chunks = append(chunks, old)
		}
	}

	slices.Sort(chunks)
	r.chunks = chunks
}
