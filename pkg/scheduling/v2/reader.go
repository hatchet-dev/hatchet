package v2

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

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

	// The polling tier (review block 15). A live namespace is hot, polled every backstop tick,
	// until idleAfter consecutive polls returned nothing new while its loop had nothing queued,
	// assigned or waiting; it is then idle and polled on an exponential schedule from twice the
	// tick up to its cap. A wake-up carrying anything but heartbeats makes it hot again at once.
	emptyPolls int
	idle       bool
	backoff    time.Duration
	nextPollAt time.Time
}

// idleAfter is how many consecutive polls of a quiet namespace return nothing before it is idle.
const idleAfter = 4

// hot makes the namespace hot: polled every tick from the next one on.
func (st *nsState) hot() {
	st.emptyPolls, st.idle, st.backoff = 0, false, 0
}

// due reports whether the namespace is read by a poll at now: always while hot or catching up.
func (st *nsState) due(now time.Time) bool {
	return !st.idle || !now.Before(st.nextPollAt)
}

// rest records an empty poll of a quiet namespace at now, with cap the longest it may go
// unpolled: after idleAfter of them the namespace is idle and its next poll is one doubling
// further away, up to cap.
func (st *nsState) rest(now time.Time, tick, cap time.Duration) {
	st.emptyPolls++

	if st.emptyPolls < idleAfter {
		return
	}

	st.idle = true
	st.backoff = min(max(2*st.backoff, 2*tick), cap)
	st.nextPollAt = now.Add(st.backoff)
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
// ceiling, when positive, is as far as applied may go this poll: the re-read found more unseen rows
// than one page and only those up to the ceiling were fetched; a bound above it stays pending until
// a later poll has fetched the rest.
func (st *nsState) advance(xmin uint64, ceiling int64) {
	i := 0

	for ; i < len(st.pending); i++ {
		p := st.pending[i]

		if p.m <= st.applied {
			continue
		}

		if xmin < p.bound {
			break
		}

		m := p.m

		if ceiling > 0 && m > ceiling {
			m = ceiling
		}

		st.applied = max(st.applied, m)

		for id := range st.seen {
			if id <= m {
				delete(st.seen, id)
			}
		}

		if m < p.m {
			// the rest of this bound's window waits for the rows above the ceiling
			break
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
	// tick is the backstop interval, the unit of the idle tier's schedule; zero: no idle tier
	tick time.Duration
	// chunks are the chunk tables the next poll reads, from the previous poll
	chunks []int64
	// draining are chunks that left the partition's open/closing list while a namespace this
	// reader serves had not been read with them listed since: chunk id -> the namespaces still
	// owed such a read. A sealed chunk's rows are all committed, but a namespace that was idle or
	// busy when it sealed may not have read them (its wake-up may have been lost), and once the
	// chunk is off the list no poll reads it; so a chunk stays listed until every namespace has
	// polled with it listed (retain).
	draining map[int64]map[int64]struct{}
	ns       map[int64]*nsState
	// order is the namespaces in the order their reads are queued, the same every poll
	order []int64
}

func newReader(page int32, chunks []int64) *reader {
	return &reader{page: page, chunks: chunks, ns: make(map[int64]*nsState), draining: make(map[int64]map[int64]struct{})}
}

// newTieredReader is a reader with the idle tier: tick is the backstop interval its schedule is
// built from. A reader without one (newReader, the OLAP follower's) polls every namespace on every
// poll.
func newTieredReader(page int32, tick time.Duration, chunks []int64) *reader {
	r := newReader(page, chunks)
	r.tick = tick

	return r
}

// idleness says, for a namespace, how long it may go unpolled while idle, and whether its loop is
// quiet (nothing queued, assigned or waiting) so that it may be idle at all.
type idleness func(tenantNamespaceID int64) (cap time.Duration, quiet bool)

// alwaysHot is the idleness of a reader without an idle tier.
func alwaysHot(int64) (time.Duration, bool) { return 0, false }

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
// returned yet, and the namespaces whose log must be read instead. A row of a namespace this reader
// does not serve is another owner's (or one placed since the last tick, which the next tick adds and
// the cursor read then covers) and is dropped; so is a row of a namespace still catching up, which
// its cursor read returns in order (a wake-up above the horizon would turn the pages below it into
// one wide re-read). A wake-up row moves readPos but appends no pending bound (no xid was taken):
// the next poll re-reads (applied, readPos] and its bound covers it.
//
// For the same reason a wake-up row may move readPos only so far above applied (jump): the window
// (applied, readPos] is re-read in full by every poll until it clears, and applied clears one poll
// behind the reads, so a wake-up that jumped readPos to the head of a backlog would make every poll
// re-read the whole backlog (measured: 260k rows in one poll with the loop busy). A row beyond the
// jump is dropped here and its namespace is returned for a read: the cursor read returns the row in
// order, one page at a time, which is also the cheaper path per row. Under a sustained rate the
// namespace alternates between the two: wake-ups while the window is short, pages while it is not.
//
// A wake-up is activity: it makes an idle namespace hot, so that a sibling wake-up the bus lost
// is found by the next tick. A worker's heartbeat alone is not: it is applied from the row here,
// and the heartbeat timeout bounds the idle cap of a namespace with workers (idleness), so a
// heartbeat whose wake-up was lost is still read in time.
func (r *reader) observe(rows []repov2.EventRow) (out map[int64][]repov2.EventRow, read []int64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	out = make(map[int64][]repov2.EventRow)
	jump := int64(r.page) * jumpPages

	for _, row := range rows {
		st, ok := r.ns[row.TenantNamespaceID]

		if !ok || !st.live() || row.ID <= st.applied {
			continue
		}

		if row.Kind != repov2.EventKindWorkerHeartbeat {
			st.hot()
		}

		if _, ok := st.seen[row.ID]; ok {
			continue
		}

		// beyond the jump and above everything read so far: left to the cursor read. A row inside
		// the window is still observed: that only shrinks what the re-read hands over
		if row.ID > st.readPos && row.ID > st.applied+jump {
			if !slices.Contains(read, row.TenantNamespaceID) {
				read = append(read, row.TenantNamespaceID)
			}

			continue
		}

		st.seen[row.ID] = struct{}{}
		out[row.TenantNamespaceID] = append(out[row.TenantNamespaceID], row)

		if row.ID > st.readPos {
			st.readPos = row.ID
		}
	}

	return out, read
}

// jumpPages is how far above applied, in pages, a wake-up row may move a namespace's readPos; rows
// beyond it are read from the log instead (observe).
const jumpPages = 2

// promote makes the namespaces hot: their wake-ups overflowed, and the log is read for them.
func (r *reader) promote(tenantNamespaceIDs []int64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, id := range tenantNamespaceIDs {
		if st, ok := r.ns[id]; ok {
			st.hot()
		}
	}
}

// poll runs one batched read of every namespace that is accepting rows and due at now and
// returns, by namespace, the rows not returned before, in id order. A namespace that is not
// accepting, or idle and not due yet, is left out entirely, its positions untouched: nothing of it
// was re-read, so nothing of it may clear. When no namespace is due (an empty partition, or every
// namespace idle) the database is not read at all. After the read, a namespace that got nothing
// while its loop is quiet (idleness) moves toward or along the idle schedule; one that got rows is
// hot.
//
// Statement order inside the batch is the whole correctness argument (POC A, B3):
//
//	[1] S := pg_current_snapshot()        taken BEFORE the reads of this poll
//	per namespace N, in order:
//	  [2] re-read of (applied_N, readPos_N] when not empty, ids only
//	  [3] new rows: tenant_namespace_id = N AND id > readPos_N, one page, over the open and closing chunks
//	[4] X := pg_current_xact_id()         taken AFTER the reads
//	[5] the rows of [2] no wake-up delivered, fetched by id: a second round trip, only when there are any
//
// A read that moves readPos_N to M is pending with X: every transaction in flight at the read (and
// so able to hold an id below M) had an xid below X. A later poll clears the pending read when its
// S.xmin >= X: those transactions have all ended, and because S precedes that poll's re-read,
// whatever they committed is visible to it.
func (r *reader) poll(ctx context.Context, repo repov2.SchedulerRepository, partitionID int16, accepting func(tenantNamespaceID int64) bool) (map[int64][]repov2.EventRow, error) {
	return r.pollTiered(ctx, repo, partitionID, accepting, alwaysHot, time.Now())
}

// pollTiered is poll with the idle tier: idle says which namespaces may rest and for how long, and
// now is the poll's instant.
func (r *reader) pollTiered(ctx context.Context, repo repov2.SchedulerRepository, partitionID int16, accepting func(tenantNamespaceID int64) bool, idle idleness, now time.Time) (map[int64][]repov2.EventRow, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	read := slices.DeleteFunc(slices.Clone(r.order), func(id int64) bool { return !accepting(id) || !r.ns[id].due(now) })

	// nothing due (every namespace idle, or none placed here yet): no statement runs. The chunk
	// list is refreshed by the next poll that reads, before anything it reads can clear (a window
	// clears one poll after the read that bounded it)
	if len(read) == 0 {
		return nil, nil
	}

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

	// the window's rows no wake-up delivered: fetched now, one page per namespace at most, lowest
	// ids first; a namespace with more than a page of them gets a ceiling on applied until the rest
	// are fetched by the polls that follow (every poll re-reads the ids of what is still open)
	want := make(map[int64][]repov2.EventPos)
	ceilings := make(map[int64]int64)

	for _, id := range read {
		st := r.ns[id]
		rows := res.Rows[id]

		if rows == nil {
			continue
		}

		var missing []repov2.EventPos

		for _, pos := range rows.Range {
			if _, ok := st.seen[pos.ID]; !ok {
				missing = append(missing, pos)
			}
		}

		if len(missing) > int(r.page) {
			ceilings[id] = missing[r.page-1].ID
			missing = missing[:r.page]
		}

		if len(missing) > 0 {
			want[id] = missing
		}
	}

	var fetched map[int64][]repov2.EventRow

	if len(want) > 0 {
		fetched, err = repo.FetchNamespaceEvents(ctx, want)

		if errors.Is(err, repov2.ErrChunkGone) {
			r.chunks = nil
			return nil, nil
		}

		if err != nil {
			return nil, err
		}
	}

	out := make(map[int64][]repov2.EventRow)

	for _, id := range read {
		st := r.ns[id]
		rows := res.Rows[id]
		var got []repov2.EventRow

		if rows != nil {
			for _, row := range fetched[id] {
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

		st.advance(res.Xmin, ceilings[id])

		// a read, a wake-up or the horizon moved readPos: bound the transactions that may hold an
		// id below it. Wake-up rows were committed before the batch ran, so the writers of any id
		// below theirs took an xid before this bound too.
		if st.readPos > st.applied && (len(st.pending) == 0 || st.readPos > st.pending[len(st.pending)-1].m) {
			st.pending = append(st.pending, pendingRead{m: st.readPos, bound: res.Bound})
		}

		if len(got) > 0 {
			out[id] = got
		}

		r.tier(st, id, len(got), idle, now)
	}

	r.retain(res, read)

	return out, nil
}

// tier moves a namespace along the polling tiers after a poll that returned got rows for it.
func (r *reader) tier(st *nsState, id int64, got int, idle idleness, now time.Time) {
	if got > 0 || !st.live() || r.tick <= 0 {
		st.hot()
		return
	}

	cap, quiet := idle(id)

	if !quiet || cap <= 0 {
		st.hot()
		return
	}

	st.rest(now, r.tick, cap)
}

// idleCount is how many namespaces are idle, for the log.
func (r *reader) idleCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	n := 0

	for _, st := range r.ns {
		if st.idle {
			n++
		}
	}

	return n
}

// retain replaces the chunk list with the poll's, keeping a chunk that left it (sealed) while this
// poll still returned rows from it, a namespace's window is not empty, or a namespace has not
// been read with it listed since it left (draining): a sealed chunk's rows are all committed, but
// a cursor may not have read them yet. read is the namespaces this poll read, with the old list.
func (r *reader) retain(res *repov2.PollResult, read []int64) {
	if len(res.Chunks) == 0 {
		return
	}

	chunks := res.Chunks

	for _, old := range r.chunks {
		if slices.Contains(chunks, old) {
			delete(r.draining, old)
			continue
		}

		owed, draining := r.draining[old]

		if !draining {
			owed = make(map[int64]struct{}, len(r.ns))

			for id := range r.ns {
				owed[id] = struct{}{}
			}

			r.draining[old] = owed
		}

		for _, id := range read {
			delete(owed, id)
		}

		keep := len(owed) > 0

		for _, nr := range res.Rows {
			if slices.ContainsFunc(nr.New, func(row repov2.EventRow) bool { return row.ChunkID == old }) ||
				slices.ContainsFunc(nr.Range, func(pos repov2.EventPos) bool { return pos.ChunkID == old }) {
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
		} else {
			delete(r.draining, old)
		}
	}

	slices.Sort(chunks)
	r.chunks = chunks
}
