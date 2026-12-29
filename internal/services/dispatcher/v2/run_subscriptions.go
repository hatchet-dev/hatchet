package v2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	pkgauthz "github.com/hatchet-dev/hatchet/pkg/auth/authz"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// The run subscriptions (SubscribeToWorkflowRuns, SubscribeToWorkflowEvents) are served off the
// partition wake-ups the writers already publish (pkg/repository/v2/wakeup.go): every wake-up
// carries the header of every row its batch appended, so a lifecycle event of a watched run is
// matched in memory by topic id and kind, with no read; a completed run's output is then read once
// by primary key from the chunk the row names. Nothing is written for a subscription and no writer
// does anything extra for it. A wake-up is best effort (pub/sub, and the LISTEN of a subscription
// made after the lookup may not be in place yet), so a session re-reads the finalized view for its
// open runs once a tick (runBackstopInterval, v1's poll interval): a lost wake-up costs one tick.

// runBackstopInterval is how often a session re-reads its open runs.
const runBackstopInterval = time.Second

// streamDrain is how long a stream session holds a run's final event: the run's chunks come on
// their own subject, so the last of them may arrive just after it, and the hangup ends the stream.
const streamDrain = 250 * time.Millisecond

// partitionLinger is how long a partition's subscription outlives its last watch: a client that
// runs tasks one after the other would otherwise subscribe and unsubscribe once per run.
const partitionLinger = 30 * time.Second

// runWatcher is the process's one subscriber of the partition wake-up subjects: a subject is
// subscribed while a session watches a run whose namespace is on that partition, and dropped
// when the last one leaves. Rows are fanned out to the sessions watching their topic.
type runWatcher struct {
	d *Dispatcher

	mu         sync.Mutex
	topics     map[uuid.UUID]map[*runSession]struct{}
	partitions map[int16]*partitionSubscription
	closed     bool
}

type partitionSubscription struct {
	refs int
	// unsubscribe drops the partition's wake-up and stream subscriptions
	unsubscribe func() error
	// idleSince is when the last watch left; the linger is measured from it
	idleSince time.Time
}

func newRunWatcher(d *Dispatcher) *runWatcher {
	return &runWatcher{d: d, topics: make(map[uuid.UUID]map[*runSession]struct{}), partitions: make(map[int16]*partitionSubscription)}
}

// watch registers the session's interest in a topic on a partition, subscribing the partition's
// wake-up subject when nobody watched it yet. The subscribe is a round trip, made under the lock:
// registrations are serialized, which is cheap next to the lookups around them.
func (w *runWatcher) watch(topicID uuid.UUID, partitionID int16, s *runSession) error {
	if w.d.pubsub == nil {
		return errors.New("no pub/sub: run subscriptions are served by the backstop only")
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return errors.New("the dispatcher is stopping")
	}

	p, ok := w.partitions[partitionID]

	if !ok {
		handle := func(msg *msgqueue.Message) error {
			w.handle(msg)
			return nil
		}

		unsubscribeWakeups, err := w.d.pubsub.Sub(msgqueue.V2PartitionTopic(partitionID), handle)

		if err != nil {
			return fmt.Errorf("could not subscribe to partition %d: %w", partitionID, err)
		}

		unsubscribeStreams, err := w.d.pubsub.Sub(msgqueue.V2StreamTopic(partitionID), handle)

		if err != nil {
			return errors.Join(fmt.Errorf("could not subscribe to the streams of partition %d: %w", partitionID, err), unsubscribeWakeups())
		}

		p = &partitionSubscription{unsubscribe: func() error { return errors.Join(unsubscribeWakeups(), unsubscribeStreams()) }}
		w.partitions[partitionID] = p
	}

	sessions, ok := w.topics[topicID]

	if !ok {
		sessions = make(map[*runSession]struct{})
		w.topics[topicID] = sessions
	}

	if _, ok := sessions[s]; !ok {
		sessions[s] = struct{}{}
		p.refs++
	}

	return nil
}

// unwatch drops a registration made by watch, and the partition's subscription with its last one.
func (w *runWatcher) unwatch(topicID uuid.UUID, partitionID int16, s *runSession) {
	w.mu.Lock()
	defer w.mu.Unlock()

	sessions, ok := w.topics[topicID]

	if !ok {
		return
	}

	if _, ok := sessions[s]; !ok {
		return
	}

	delete(sessions, s)

	if len(sessions) == 0 {
		delete(w.topics, topicID)
	}

	p, ok := w.partitions[partitionID]

	if !ok {
		return
	}

	p.refs--

	if p.refs > 0 {
		return
	}

	p.idleSince = time.Now()

	time.AfterFunc(partitionLinger, func() {
		w.mu.Lock()

		// a watch came back meanwhile (and may have left again more recently, which set its own
		// timer), or the subscription was already replaced
		if w.partitions[partitionID] != p || p.refs > 0 || time.Since(p.idleSince) < partitionLinger {
			w.mu.Unlock()
			return
		}

		delete(w.partitions, partitionID)
		w.mu.Unlock()

		// outside the lock: a backend's unsubscribe may wait for a delivery in flight, which
		// takes the lock in handle
		if err := p.unsubscribe(); err != nil {
			w.d.l.Error().Err(err).Int16("partition_id", partitionID).Msg("v2 dispatcher: could not unsubscribe from partition wake-ups")
		}
	})
}

// close drops every partition's subscription, the lingering ones included, and refuses new ones.
func (w *runWatcher) close() error {
	w.mu.Lock()
	partitions := w.partitions
	w.partitions = make(map[int16]*partitionSubscription)
	w.closed = true
	w.mu.Unlock()

	var errs error

	for id, p := range partitions {
		if err := p.unsubscribe(); err != nil {
			errs = errors.Join(errs, fmt.Errorf("could not unsubscribe from partition %d: %w", id, err))
		}
	}

	return errs
}

// mayReadRuns is false for a run token: v1 limits one to the run tree it belongs to through the
// run's auth context, which v2 runs do not carry yet, so it fails closed (as the trigger does).
func mayReadRuns(ctx context.Context) bool {
	principal, ok := pkgauthz.PrincipalFrom(ctx).(pkgauthz.TokenPrincipal)

	return !ok || principal.Kind != pkgauthz.RunToken
}

// handle is one wake-up: its rows go to the sessions watching their topics. A session's channel
// that is full drops the row; its backstop recovers a final event, as it does a lost wake-up.
func (w *runWatcher) handle(msg *msgqueue.Message) {
	if msg.ID == msgqueue.MsgIDV2Stream {
		w.handleChunks(msg)
		return
	}

	if msg.ID != msgqueue.MsgIDV2Events {
		return
	}

	for _, payload := range msg.Payloads {
		var rows []repov2.EventRow

		if err := json.Unmarshal(payload, &rows); err != nil {
			w.d.l.Error().Err(err).Msg("v2 dispatcher: dropping undecodable wake-up")
			continue
		}

		w.mu.Lock()

		for _, row := range rows {
			for s := range w.topics[row.TopicID] {
				// the message names the namespace's tenant; the session checks the namespace itself
				if s.tenantID != msg.TenantID {
					continue
				}

				select {
				case s.events <- row:
				default:
				}
			}
		}

		w.mu.Unlock()
	}
}

// handleChunks hands each chunk to the stream sessions watching its run. A session's channel that is
// full drops the chunk, which nothing recovers.
func (w *runWatcher) handleChunks(msg *msgqueue.Message) {
	for _, payload := range msg.Payloads {
		var chunk repov2.StreamChunk

		if err := json.Unmarshal(payload, &chunk); err != nil {
			w.d.l.Error().Err(err).Msg("v2 dispatcher: dropping undecodable stream chunk")
			continue
		}

		w.mu.Lock()

		for s := range w.topics[chunk.RunID] {
			if !s.streams || s.tenantID != msg.TenantID {
				continue
			}

			select {
			case s.chunks <- chunk:
			default:
			}
		}

		w.mu.Unlock()
	}
}

// runSession is one subscription stream: the runs it is waiting on, keyed by run id (the task's
// id, which is also its topic). Its loop (serve) is the one goroutine that touches its runs, so
// a run is answered exactly once, whichever of the wake-up and the backstop comes first.
type runSession struct {
	w        *runWatcher
	tenantID uuid.UUID
	// events is the watcher's hand-off; sized for a burst of wake-ups between two turns of the loop
	events chan repov2.EventRow
	open   map[uuid.UUID]*openRun
	// streams: the session hands out its runs' stream chunks, which come on chunks
	streams bool
	chunks  chan repov2.StreamChunk
}

// openRun is a run the session waits on. Until the run is found (the client may subscribe before
// the trigger's row is visible to it, or name an id that is no run) it has no placement and the
// backstop looks it up each tick, as v1's poll does.
type openRun struct {
	displayName string
	// taskName is the name the SDKs know the task by (repov2.TaskName), under which its output is
	// stored; empty until known (a run first seen final names it in its TASK_CREATED header)
	taskName string
	// placed: the run's namespace is resolved, so its events can be read and its rows recognized
	placed bool
	place  repov2.Placement
	// watched: its topic is registered with the watcher. Best effort, apart from placed: a run is
	// answered from the finalized view whether or not its wake-ups can reach the session
	watched bool
	// started is set once TASK_STARTED was handed out: the worker may report a start more than
	// once, the stream says it once (as v1's does)
	started bool
}

// runEvent is a lifecycle event of a watched run, from a wake-up or from the finalized row.
type runEvent struct {
	runID    uuid.UUID
	taskName string
	// kind is TASK_STARTED or one of the final kinds
	kind    repov2.EventKind
	attempt *int32
	// errorMessage is set for a failed or cancelled run (empty when the run had no message, as v1
	// reports a cancelled task); output is a completed run's body
	errorMessage *string
	output       []byte
	// stepErrors are a failed DAG run's, by step
	stepErrors map[string]string
	// chunk is set for a stream chunk of the run, in place of a lifecycle event
	chunk *repov2.StreamChunk
}

func (e *runEvent) final() bool {
	return e.chunk == nil && e.kind != repov2.EventKindTaskStarted
}

func (w *runWatcher) newSession(tenantID uuid.UUID) *runSession {
	return &runSession{w: w, tenantID: tenantID, events: make(chan repov2.EventRow, 256), open: make(map[uuid.UUID]*openRun), chunks: make(chan repov2.StreamChunk, 1024)}
}

// serve runs the session until ctx ends: requests are the client's run ids (nil when the session
// has its one run already), emit takes each event in order; a final event closes its run.
func (s *runSession) serve(ctx context.Context, requests <-chan uuid.UUID, emit func(*runEvent) error) error {
	defer s.end()

	ticker := time.NewTicker(runBackstopInterval)
	defer ticker.Stop()

	// held are a stream session's final events, delivered once drain fires
	var (
		held  []*runEvent
		drain <-chan time.Time
	)

	for {
		var events []*runEvent

		select {
		case <-ctx.Done():
			return nil
		case chunk := <-s.chunks:
			events = append(events, &runEvent{runID: chunk.RunID, chunk: &chunk})
		case <-drain:
			if err := s.deliver(held, emit); err != nil {
				return err
			}

			held, drain = nil, nil

			continue
		case id := <-requests:
			ev, _, err := s.add(ctx, id)

			if err != nil {
				// the run stays open; the backstop tries again
				s.w.d.l.Warn().Err(err).Str("run_id", id.String()).Msg("v2 dispatcher: could not subscribe to run")
				continue
			}

			if ev != nil {
				events = append(events, ev)
			}
		case row := <-s.events:
			ev, err := s.fromRow(ctx, row)

			if err != nil {
				s.w.d.l.Warn().Err(err).Str("run_id", row.TopicID.String()).Msg("v2 dispatcher: could not read the run's event")
				continue
			}

			if ev != nil {
				events = append(events, ev)
			}
		case <-ticker.C:
			found, err := s.backstop(ctx)

			if err != nil {
				if ctx.Err() == nil {
					s.w.d.l.Warn().Err(err).Msg("v2 dispatcher: could not re-read the subscribed runs")
				}

				continue
			}

			events = found
		}

		// a stream session's final events wait for the run's late chunks
		if s.streams {
			for _, ev := range events {
				if ev.final() && !slices.ContainsFunc(held, func(h *runEvent) bool { return h.runID == ev.runID }) {
					held = append(held, ev)
				}
			}

			events = slices.DeleteFunc(events, (*runEvent).final)

			if len(held) > 0 && drain == nil {
				drain = time.After(streamDrain)
			}
		}

		if err := s.deliver(events, emit); err != nil {
			return err
		}
	}
}

// deliver emits the events, forgetting the runs whose final event it is.
func (s *runSession) deliver(events []*runEvent, emit func(*runEvent) error) error {
	for _, ev := range events {
		if ev.final() {
			s.forget(ev.runID)
		}

		if err := emit(ev); err != nil {
			return err
		}
	}

	return nil
}

// add starts waiting on a run. It returns the run's final event when the run is already final,
// whether the run was found, and the error of the lookup or of the subscription. A run that is
// live is watched first and looked up again, so a run that ends between the lookup and the watch
// is still answered.
func (s *runSession) add(ctx context.Context, id uuid.UUID) (*runEvent, bool, error) {
	r, ok := s.open[id]

	if !ok {
		r = &openRun{}
		s.open[id] = r
	}

	runs, err := s.w.d.repo.Views().LookupRuns(ctx, s.tenantID, []uuid.UUID{id})

	if err != nil {
		return nil, false, err
	}

	if len(runs) == 0 {
		return nil, false, nil
	}

	if err := s.place(ctx, r, runs[0]); err != nil {
		if !r.placed || runs[0].Final == nil {
			return nil, true, err
		}

		// not watched, but final: answered all the same
		s.w.d.l.Warn().Err(err).Str("run_id", id.String()).Msg("v2 dispatcher: could not watch run")
	}

	if runs[0].Final != nil {
		ev, err := s.fromFinal(ctx, r, runs[0])

		return ev, true, err
	}

	// the watch is in place; a run that ended since the first lookup has no wake-up for us
	runs, err = s.w.d.repo.Views().LookupRuns(ctx, s.tenantID, []uuid.UUID{id})

	if err != nil {
		return nil, true, err
	}

	if len(runs) == 0 || runs[0].Final == nil {
		return nil, true, nil
	}

	ev, err := s.fromFinal(ctx, r, runs[0])

	return ev, true, err
}

// place resolves the run's namespace to its partition and watches its topic there. A watch that
// cannot be made (no pub/sub, a failed subscribe) is retried by the backstop, which answers a final
// run without it.
func (s *runSession) place(ctx context.Context, r *openRun, run *repov2.RunLookup) error {
	if !r.placed {
		place, err := s.w.d.repo.Partitions().Resolve(ctx, s.tenantID, run.Namespace)

		if err != nil {
			return err
		}

		r.displayName = run.DisplayName
		r.placed = true
		r.place = place
	}

	if r.taskName == "" && run.ActionID != "" {
		r.taskName = repov2.TaskName(run.DisplayName, run.ActionID)
	}

	if r.watched || run.Final != nil {
		return nil
	}

	if err := s.w.watch(run.ID, r.place.PartitionID, s); err != nil {
		return err
	}

	r.watched = true

	return nil
}

// forget stops waiting on a run.
func (s *runSession) forget(id uuid.UUID) {
	r, ok := s.open[id]

	if !ok {
		return
	}

	delete(s.open, id)

	if r.watched {
		s.w.unwatch(id, r.place.PartitionID, s)
	}
}

// end drops every watch of the session.
func (s *runSession) end() {
	for id := range s.open {
		s.forget(id)
	}
}

// backstop looks up every open run and returns the final events of those that are final. A run
// that was not found before and is now live is placed (its wake-ups reach the session from here on).
func (s *runSession) backstop(ctx context.Context) ([]*runEvent, error) {
	if len(s.open) == 0 {
		return nil, nil
	}

	ids := make([]uuid.UUID, 0, len(s.open))

	for id := range s.open {
		ids = append(ids, id)
	}

	runs, err := s.w.d.repo.Views().LookupRuns(ctx, s.tenantID, ids)

	if err != nil {
		return nil, err
	}

	var events []*runEvent

	for _, run := range runs {
		r := s.open[run.ID]

		if err := s.place(ctx, r, run); err != nil {
			s.w.d.l.Warn().Err(err).Str("run_id", run.ID.String()).Msg("v2 dispatcher: could not subscribe to run")

			if !r.placed {
				continue
			}
		}

		if run.Final == nil {
			continue
		}

		ev, err := s.fromFinal(ctx, r, run)

		if err != nil {
			s.w.d.l.Warn().Err(err).Str("run_id", run.ID.String()).Msg("v2 dispatcher: could not read the run's result")
			continue
		}

		events = append(events, ev)
	}

	return events, nil
}

// fromFinal is the final event of a finalized run, its output read from the log when it completed.
// A run the session never saw live takes its task name from its TASK_CREATED header (the finalized
// row does not copy the action id, and the version row may have been rewritten since).
func (s *runSession) fromFinal(ctx context.Context, r *openRun, run *repov2.RunLookup) (*runEvent, error) {
	if r.taskName == "" {
		header, _, err := s.w.d.repo.Views().ReadEvent(ctx, r.place.TenantNamespaceID, run.Chunks, run.ID, run.CreatedEventID)

		if err != nil {
			return nil, err
		}

		var created repov2.TaskCreatedHeader

		if err := json.Unmarshal(header, &created); err != nil {
			return nil, err
		}

		r.taskName = repov2.TaskName(run.DisplayName, created.ActionID)
	}

	ev := &runEvent{runID: run.ID, taskName: r.taskName}

	switch run.Final.Status {
	case repov2.TaskFinalStatusCompleted:
		ev.kind = repov2.EventKindTaskCompleted

		// the final event is in the last chunk, or the one before it
		chunks := slices.Clone(run.Chunks)
		slices.Reverse(chunks)

		_, output, err := s.w.d.repo.Views().ReadEvent(ctx, r.place.TenantNamespaceID, chunks, run.ID, run.Final.EventID)

		if err != nil {
			return nil, err
		}

		ev.output = repov2.UnwrapOutput(output, r.taskName, r.displayName)
	case repov2.TaskFinalStatusFailed, repov2.TaskFinalStatusCancelled:
		ev.kind = repov2.EventKindTaskFailed

		if run.Final.Status == repov2.TaskFinalStatusCancelled {
			ev.kind = repov2.EventKindTaskCancelled
		}

		ev.errorMessage = run.Final.ErrorMessage

		if ev.errorMessage == nil {
			ev.errorMessage = new(string)
		}

		if r.taskName == "" && run.Final.Status == repov2.TaskFinalStatusFailed {
			chunks := slices.Clone(run.Chunks)
			slices.Reverse(chunks)

			header, _, err := s.w.d.repo.Views().ReadEvent(ctx, r.place.TenantNamespaceID, chunks, run.ID, run.Final.EventID)

			if err != nil {
				return nil, err
			}

			var final repov2.ReportHeader

			if err := json.Unmarshal(header, &final); err != nil {
				return nil, err
			}

			ev.stepErrors = final.StepErrors
		}
	default:
		return nil, fmt.Errorf("unknown final status %s", run.Final.Status)
	}

	return ev, nil
}

// fromRow is the event a wake-up row is for one of the session's runs, or nil when the row is not
// a lifecycle event of a run this session waits on in that namespace.
func (s *runSession) fromRow(ctx context.Context, row repov2.EventRow) (*runEvent, error) {
	r, ok := s.open[row.TopicID]

	if !ok || !r.placed || r.place.TenantNamespaceID != row.TenantNamespaceID {
		return nil, nil
	}

	if _, ok := resourceEventTypes[row.Kind]; !ok {
		return nil, nil
	}

	var header repov2.ReportHeader

	if err := json.Unmarshal(row.Header, &header); err != nil {
		return nil, err
	}

	ev := &runEvent{runID: row.TopicID, taskName: r.taskName, kind: row.Kind, attempt: header.Attempt}

	if !ev.final() {
		if r.started {
			return nil, nil
		}

		r.started = true

		return ev, nil
	}

	if row.Kind != repov2.EventKindTaskCompleted {
		ev.errorMessage = header.Error

		if ev.errorMessage == nil {
			ev.errorMessage = new(string)
		}

		ev.stepErrors = header.StepErrors

		return ev, nil
	}

	_, output, err := s.w.d.repo.Views().ReadEvent(ctx, row.TenantNamespaceID, []int64{row.ChunkID}, row.TopicID, row.ID)

	if err != nil {
		// a row that is not there yet is not a failure of the session: the backstop reads the
		// finalized view, which is committed with the event
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}

		return nil, err
	}

	ev.output = repov2.UnwrapOutput(output, r.taskName, r.displayName)

	return ev, nil
}
