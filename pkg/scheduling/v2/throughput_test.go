package v2

import (
	"cmp"
	"compress/gzip"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// TestSchedulerThroughput runs the namespace loop in memory as fast as it goes: apply what came
// in, pass, apply the pass's own events. Every task assigned completes the cycle after, and new
// tasks keep the backlog full, so it measures the loop's ceiling with no database in it.
//
//	SCHEDULER_THROUGHPUT=synthetic        generated workers and tasks (see the _WORKERS, _SLOTS and
//	                                      _ACTIONS knobs below)
//	SCHEDULER_THROUGHPUT=events.csv[.gz]  the workers, rate limits, pauses and tasks of a dump:
//
//	\copy (SELECT tenant_namespace_id, topic_id, id, kind, inserted_at, payload FROM v2_stream_event ORDER BY id) TO 'events.csv' CSV HEADER
//
// A dump's tasks are created in log order and created again under new ids once used up. Workers
// stay up for the whole run: liveness is not what this measures. Run with -v to see the table.
func TestSchedulerThroughput(t *testing.T) {
	source := os.Getenv("SCHEDULER_THROUGHPUT")

	if source == "" {
		t.Skip("set SCHEDULER_THROUGHPUT to synthetic or a dump of v2_stream_event")
	}

	var w workload

	if source == "synthetic" {
		w = syntheticWorkload(envInt(t, "_WORKERS", 10), envInt(t, "_SLOTS", 100), envInt(t, "_ACTIONS", 10))
	} else {
		w = dumpedWorkload(t, source, int64(envInt(t, "_NAMESPACE", 0)))
	}

	require.NotEmpty(t, w.tasks, "the workload has no TASK_CREATED")

	r := newReplay(w, envInt(t, "_BACKLOG", 100_000))
	warmup, cycles := envInt(t, "_WARMUP", 20), envInt(t, "_CYCLES", 200)

	for range warmup {
		r.cycle()
	}

	var stats []cycleStats

	for range cycles {
		stats = append(stats, r.cycle())
	}

	for _, wk := range r.s.workers {
		for slotType, n := range wk.used {
			require.LessOrEqual(t, n, wk.max[slotType], "worker %s over its %s slots", wk.id, slotType)
		}
	}

	report(t, w, r, stats)
}

type workload struct {
	name string
	// setup are the events that shape the namespace: workers, rate limits, pauses
	setup []repov2.EventRow
	// tasks are TASK_CREATED events, in log order
	tasks []repov2.EventRow
	start time.Time
}

func syntheticWorkload(workers, slots, actions int) workload {
	w := workload{name: fmt.Sprintf("synthetic: %d workers x %d slots over %d actions", workers, slots, actions), start: t0}

	names := make([]string, actions)

	for i := range names {
		names[i] = fmt.Sprintf("action-%d", i)
	}

	var eventID int64

	for i := range workers {
		eventID++
		w.setup = append(w.setup, workerUp(eventID, workerID(i), int32(slots), names...)) //nolint:gosec
	}

	// one action after another, so every queue has tasks
	for i := range 100_000 {
		eventID++
		w.tasks = append(w.tasks, created(eventID, taskID(i), names[i%actions]))
	}

	return w
}

var setupKinds = map[repov2.EventKind]bool{
	repov2.EventKindWorkerUp:          true,
	repov2.EventKindWorkerSlotsPut:    true,
	repov2.EventKindWorkerActionsPut:  true,
	repov2.EventKindWorkerLabelsPut:   true,
	repov2.EventKindRateLimitPut:      true,
	repov2.EventKindRateLimitPaused:   true,
	repov2.EventKindTaskVersionPaused: true,
}

// dumpedWorkload reads a CSV dump with a header row, in any column order. The header can come as
// the framed payload or as a header column of its own.
func dumpedWorkload(t *testing.T, path string, namespace int64) workload {
	f, err := os.Open(path)
	require.NoError(t, err)

	defer f.Close()

	var in io.Reader = f

	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		require.NoError(t, err)

		defer gz.Close()

		in = gz
	}

	cr := csv.NewReader(in)
	cr.ReuseRecord = true

	head, err := cr.Read()
	require.NoError(t, err)

	col := make(map[string]int)

	for i, name := range head {
		col[strings.TrimSpace(name)] = i
	}

	for _, need := range []string{"id", "topic_id", "kind"} {
		require.Contains(t, col, need, "the dump has no %s column", need)
	}

	_, hasPayload := col["payload"]
	_, hasHeader := col["header"]
	require.True(t, hasPayload || hasHeader, "the dump has neither a payload nor a header column")

	byNamespace := make(map[int64]*workload)

	for line := 2; ; line++ {
		rec, err := cr.Read()

		if err == io.EOF {
			break
		}

		require.NoError(t, err)

		row, ns, err := dumpedRow(col, rec)
		require.NoError(t, err, "line %d", line)

		if !setupKinds[row.Kind] && row.Kind != repov2.EventKindTaskCreated {
			continue
		}

		w, ok := byNamespace[ns]

		if !ok {
			w = &workload{}
			byNamespace[ns] = w
		}

		if row.Kind == repov2.EventKindTaskCreated {
			w.tasks = append(w.tasks, row)
		} else {
			w.setup = append(w.setup, row)
		}

		w.start = latest(w.start, row.InsertedAt)
	}

	// the namespace asked for, else the one with the most tasks
	if namespace == 0 {
		for ns, w := range byNamespace {
			if namespace == 0 || len(w.tasks) > len(byNamespace[namespace].tasks) {
				namespace = ns
			}
		}
	}

	w, ok := byNamespace[namespace]
	require.True(t, ok, "namespace %d is not in the dump", namespace)

	slices.SortFunc(w.setup, byEventID)
	slices.SortFunc(w.tasks, byEventID)
	w.name = fmt.Sprintf("%s, namespace %d", path, namespace)

	if w.start.IsZero() {
		w.start = t0
	}

	return *w
}

func byEventID(a, b repov2.EventRow) int { return cmp.Compare(a.ID, b.ID) }

func dumpedRow(col map[string]int, rec []string) (repov2.EventRow, int64, error) {
	var row repov2.EventRow
	var ns int64
	var err error

	if row.ID, err = strconv.ParseInt(rec[col["id"]], 10, 64); err != nil {
		return row, 0, err
	}

	if row.TopicID, err = uuid.Parse(rec[col["topic_id"]]); err != nil {
		return row, 0, err
	}

	kind, err := strconv.ParseInt(rec[col["kind"]], 10, 16)

	if err != nil {
		return row, 0, err
	}

	row.Kind = repov2.EventKind(kind)

	if i, ok := col["tenant_namespace_id"]; ok {
		if ns, err = strconv.ParseInt(rec[i], 10, 64); err != nil {
			return row, 0, err
		}
	}

	if i, ok := col["chunk_id"]; ok {
		if row.ChunkID, err = strconv.ParseInt(rec[i], 10, 64); err != nil {
			return row, 0, err
		}
	}

	if i, ok := col["inserted_at"]; ok {
		if row.InsertedAt, err = parseTimestamptz(rec[i]); err != nil {
			return row, 0, err
		}
	}

	if i, ok := col["header"]; ok {
		row.Header, err = byteaOrText(rec[i])
	} else {
		var payload []byte

		if payload, err = byteaOrText(rec[col["payload"]]); err == nil {
			row.Header, err = repov2.HeaderOf(payload)
		}
	}

	// the reader keeps a row's header past the next record
	row.Header = slices.Clone(row.Header)

	return row, ns, err
}

// byteaOrText decodes Postgres's hex output for bytea (\x...), and takes any other value as text.
func byteaOrText(v string) ([]byte, error) {
	if hexed, ok := strings.CutPrefix(v, `\x`); ok {
		return hex.DecodeString(hexed)
	}

	return []byte(v), nil
}

func parseTimestamptz(v string) (time.Time, error) {
	for _, layout := range []string{"2006-01-02 15:04:05.999999-07", "2006-01-02 15:04:05.999999-07:00", time.RFC3339Nano} {
		if at, err := time.Parse(layout, v); err == nil {
			return at, nil
		}
	}

	return time.Time{}, fmt.Errorf("bad timestamptz %q", v)
}

// replay plays the namespace loop over a workload, writing every decision as the writer would.
type replay struct {
	s       *scheduler
	w       workload
	backlog int
	// next is the workload's next task; round counts how often it was used up
	next  int
	round int
	// running are the tasks assigned last cycle, which complete this one
	running []uuid.UUID
	eventID int64
	now     time.Time
}

type cycleStats struct {
	applied, decisions       int
	apply, pass, self, cycle time.Duration
	mallocs                  uint64
}

func newReplay(w workload, backlog int) *replay {
	// no ack, heartbeat or execution deadline falls inside the run: those are not the loop's work
	s := newScheduler(uuid.Nil, "default", 1, PoolOpts{AckTimeout: 24 * time.Hour, HeartbeatTimeout: 24 * time.Hour, MaxReassignments: 10})

	for _, row := range w.setup {
		s.apply(row)
	}

	s.goLive(w.start)

	r := &replay{s: s, w: w, backlog: backlog, now: w.start}
	r.eventID = slices.MaxFunc(append(slices.Clone(w.setup), w.tasks...), byEventID).ID

	return r
}

func (r *replay) cycle() cycleStats {
	var st cycleStats

	inbound := make([]repov2.EventRow, 0, len(r.running))

	for _, id := range r.running {
		inbound = append(inbound, r.event(id, repov2.EventKindTaskCompleted, repov2.ReportHeader{At: r.now}))
	}

	r.running = r.running[:0]

	queued := len(r.s.backoff)

	for _, q := range r.s.queues {
		queued += q.Len()
	}

	for ; queued < r.backlog; queued++ {
		inbound = append(inbound, r.nextTask())
	}

	st.applied = len(inbound)

	began := time.Now()

	for _, row := range inbound {
		r.s.apply(row)
	}

	st.apply = time.Since(began)

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)

	began = time.Now()
	d := r.s.pass(r.now)
	st.pass = time.Since(began)

	runtime.ReadMemStats(&after)

	st.mallocs = after.Mallocs - before.Mallocs
	st.decisions = d.Len()

	written := r.written(d)

	began = time.Now()

	for _, row := range written {
		r.s.apply(row)
	}

	r.s.releaseUnwritten()
	st.self = time.Since(began)

	st.cycle = st.apply + st.pass + st.self
	r.now = r.now.Add(st.cycle)

	return st
}

// nextTask is the workload's next TASK_CREATED, under a new id once the workload was used up.
func (r *replay) nextTask() repov2.EventRow {
	if r.next == len(r.w.tasks) {
		r.next, r.round = 0, r.round+1
	}

	row := r.w.tasks[r.next]
	r.next++

	if r.round > 0 {
		r.eventID++
		row.ID, row.TopicID = r.eventID, uuid.Must(uuid.NewV7())
	}

	return row
}

// written are the events the pass's write would append.
func (r *replay) written(d decisions) []repov2.EventRow {
	var out []repov2.EventRow

	for _, a := range d.Assignments {
		out = append(out, r.event(a.TaskID, repov2.EventKindTaskAssigned, repov2.TaskAssignedHeader{
			WorkerID: a.WorkerID, ProcessID: a.ProcessID, Attempt: a.Attempt, At: r.now, InvocationCount: a.InvocationCount,
			ConcurrencyHeld: a.ConcurrencyHeld, RateLimits: a.RateLimits,
		}))
		r.running = append(r.running, a.TaskID)
	}

	for _, c := range d.Cancels {
		out = append(out, r.event(c.TaskID, repov2.EventKindTaskCancelled, repov2.ReportHeader{At: r.now, Reason: c.Reason}))
	}

	for _, f := range d.Fails {
		out = append(out, r.event(f.TaskID, repov2.EventKindTaskFailed, repov2.ReportHeader{At: r.now, Reason: f.Reason}))
	}

	for _, q := range d.Requeues {
		out = append(out, r.event(q.TaskID, repov2.EventKindTaskRequeued, repov2.TaskRequeuedHeader{AbandonedAttempt: q.Attempt, Reason: q.Reason, At: r.now}))
	}

	return out
}

func (r *replay) event(topic uuid.UUID, kind repov2.EventKind, header any) repov2.EventRow {
	h, err := json.Marshal(header)

	if err != nil {
		panic(err)
	}

	r.eventID++

	return repov2.EventRow{ID: r.eventID, TopicID: topic, Kind: kind, Header: h, InsertedAt: r.now}
}

func report(t *testing.T, w workload, r *replay, stats []cycleStats) {
	var total cycleStats
	var passes []time.Duration
	var cycles []time.Duration

	for _, st := range stats {
		total.applied += st.applied
		total.decisions += st.decisions
		total.apply += st.apply
		total.self += st.self
		total.cycle += st.cycle
		total.mallocs += st.mallocs
		passes = append(passes, st.pass)
		cycles = append(cycles, st.cycle)
	}

	slices.Sort(passes)
	slices.Sort(cycles)

	slots := 0

	for _, wk := range r.s.workers {
		for _, n := range wk.max {
			slots += int(n)
		}
	}

	ms := func(d time.Duration) string { return fmt.Sprintf("%.3f", float64(d)/float64(time.Millisecond)) }
	at := func(ds []time.Duration, q float64) time.Duration { return ds[int(q*float64(len(ds)-1))] }
	n := len(stats)

	t.Logf("workload: %s", w.name)
	t.Logf("%d workers, %d slots, %d tasks in the workload, backlog %d, %d cycles", len(r.s.workers), slots, len(w.tasks), r.backlog, n)
	t.Logf("decisions/s            %.0f", float64(total.decisions)/total.cycle.Seconds())
	t.Logf("decisions/pass         %.1f", float64(total.decisions)/float64(n))
	t.Logf("pass ms p50/p90/p99    %s / %s / %s", ms(at(passes, 0.5)), ms(at(passes, 0.9)), ms(at(passes, 0.99)))
	t.Logf("cycle ms p50/p90/p99   %s / %s / %s", ms(at(cycles, 0.5)), ms(at(cycles, 0.9)), ms(at(cycles, 0.99)))
	t.Logf("apply ms per 1k rows   %s", ms(time.Duration(float64(total.apply)/float64(max(total.applied, 1))*1000)))
	t.Logf("self-apply ms/cycle    %s", ms(total.self/time.Duration(n)))
	t.Logf("pass mallocs/decision  %.2f", float64(total.mallocs)/float64(max(total.decisions, 1)))
}

func envInt(t *testing.T, suffix string, fallback int) int {
	v := os.Getenv("SCHEDULER_THROUGHPUT" + suffix)

	if v == "" {
		return fallback
	}

	n, err := strconv.Atoi(v)
	require.NoError(t, err, "SCHEDULER_THROUGHPUT%s", suffix)

	return n
}
