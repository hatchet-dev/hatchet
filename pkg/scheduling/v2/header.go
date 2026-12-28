package v2

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/scheduling/dheap"
	"github.com/hatchet-dev/hatchet/pkg/scheduling/v1/concurrency"
)

// The package's types and constants. The in-memory scheduler's come first: their behaviour is in
// scheduler.go (the overview), apply.go (events), decide.go (decisions), waits.go and the files
// named after each policy. The process around it follows, outermost first, each section naming the
// file its behaviour is in.

const (
	// CancelReasonConcurrencyLimit: the task's concurrency strategy turned it away.
	CancelReasonConcurrencyLimit = "concurrency_limit"
	// CancelReasonPausedQueueTTL: the task stayed queued under a paused definition past the
	// pause's queue TTL.
	CancelReasonPausedQueueTTL = "paused_queue_ttl"
)

// scheduler is the in-memory state of one namespace, owned by the namespace's goroutine.
type scheduler struct {
	tenantID  uuid.UUID
	namespace string
	// tenantNamespaceID is v2_tenant_namespace.id, on every message pushed
	tenantNamespaceID int64

	tasks map[uuid.UUID]*task
	// assigned are the tasks the timeout scans act on (assigned or evicted), pendingTasks the
	// ones with a decision pending: a pass walks these, never the whole backlog
	assigned     map[uuid.UUID]*task
	pendingTasks map[uuid.UUID]*task
	// queues are the queued tasks by action id, each by priority then age
	queues map[string]*list.List
	// plain counts each action's queued tasks in no concurrency group; a queue with none is
	// served from what the groups admitted
	plain map[string]int
	// slotTypes counts each action's queued tasks by slot type
	slotTypes map[string]map[string]int
	// backoff are the retried tasks waiting for their retryAt, outside their queues
	backoff map[uuid.UUID]*task
	// restores are the evicted tasks whose log has moved on, to be queued again
	restores map[uuid.UUID]struct{}
	// tombstones are the final tasks, by their final event's id
	tombstones map[uuid.UUID]int64

	workers map[uuid.UUID]*worker
	// gone are the downed workers, by their WORKER_DOWN's id
	gone map[uuid.UUID]int64

	// unrouted are the satisfied entries whose task has no routable durable stream yet
	unrouted []delivery

	// groups are the concurrency groups with a task in them; bySlot finds a task by its slot
	groups map[groupKey]*concurrency.Group
	bySlot map[int64]*task
	// rateLimits and pauses are by rate limit key and by definition version
	rateLimits map[string]*rateLimit
	pauses     map[uuid.UUID]versionPause

	// waits are the namespace's durable waits on sleeps and user events (waits.go)
	waits *waitTable

	ackTimeout       time.Duration
	heartbeatTimeout time.Duration
	heapArity        int
	maxReassignments int32
}

type taskState int

const (
	taskQueued taskState = iota
	taskAssigned
	// taskEvicted: a durable task its worker gave up while it waits, on no worker and no slot
	taskEvicted
)

// pendingKind is a decision made on a task and not yet read back from the log. A task with one is
// not decided on again until its event, or any later event of the task, settles it.
type pendingKind int

const (
	pendingNone pendingKind = iota
	pendingAssign
	pendingRequeue
	pendingLost
	pendingCancel
	pendingFail
)

type task struct {
	id uuid.UUID
	// versionID is the task's definition version, which a pause holds
	versionID uuid.UUID
	actionID  string
	slotType  string
	priority  int32
	state     taskState
	pending   pendingKind

	// lastEventID is the last event of the task's topic applied
	lastEventID int64
	// createdChunkID and createdEventID locate the task's TASK_CREATED, which holds its input
	createdChunkID int64
	createdEventID int64

	workerID uuid.UUID
	// processID is the gRPC process the current assignment was sent through
	processID uuid.UUID
	// slotWorker is the worker whose slot the task holds, Nil for none
	slotWorker uuid.UUID
	// elem is the task's place in its action queue while queued
	elem *list.Element

	// attempt counts the task's assignments; invocation a durable task's runs
	attempt    int32
	invocation int32
	// acked: a worker has reported on the current assignment
	acked bool
	// ackBy is when an unacknowledged assignment is given up on, zero until the loop is live
	ackBy time.Time
	// suspect: the delivery of the current assignment may have been lost
	suspect bool
	// execTimeout is how long an assignment may run, zero for no limit; timeoutAt its deadline
	execTimeout time.Duration
	timeoutAt   time.Time
	// retryAt: a retried task waits in backoff until then
	retryAt time.Time
	// reassigns counts the times the task was given up on short of a retry; maxReassigns is the
	// task's own limit, nil for the server's
	reassigns    int32
	maxReassigns *int32

	// waiter is the durable log entry waiting on the task
	waiter      *repov2.Waiter
	concurrency []repov2.TaskConcurrency
	rateLimits  []repov2.TaskRateLimit
	affinity    affinity
}

type worker struct {
	id uuid.UUID
	// processID holds the worker's action stream, Nil while only its durable stream is up
	processID        uuid.UUID
	durableProcessID *uuid.UUID
	actions          map[string]struct{}
	labels           map[string]repov2.WorkerLabel
	// max and used are the worker's slots by slot type
	max         map[string]int32
	used        map[string]int32
	lastEventID int64
	// lastHeartbeatAt is the newest inserted_at of its UP and HEARTBEAT events
	lastHeartbeatAt time.Time
	// downing: a WORKER_DOWN verdict on it has not been read back
	downing bool
}

// delivery is a satisfied durable log entry whose worker has not been told yet.
type delivery struct {
	repov2.Waiter
	byTask  uuid.UUID
	status  string
	chunkID int64
	eventID int64
	// order is the order the worker gets its satisfied entries in
	order int64
}

// decisions is one pass: what it writes, the satisfied entries it routes by process, and wakeAt,
// the earliest instant a later pass could decide what this one could not (zero: none).
type decisions struct {
	repov2.Decisions
	deliveries map[uuid.UUID][]*repov2.DispatchMessage
	wakeAt     time.Time
}

// affinity is where a task wants to run: toward a desired worker when sticky, else by its labels.
type affinity struct {
	sticky        sqlcv2.V2StickyStrategy
	desiredWorker *uuid.UUID
	labels        []repov2.DesiredLabel
}

// waitTable is the durable waits of one namespace held in memory.
type waitTable struct {
	// byTask are the held waits, by task then node: every wait on a user event, and the sleeps due
	// before until, which is kept horizon ahead of now (zero horizon: every sleep)
	byTask  map[uuid.UUID]map[int64]*wait
	timers  dheap.Heap[timer]
	until   time.Time
	horizon time.Duration
	// ready are the satisfied waits whose DURABLE_ENTRY_SATISFIED has not been read back
	ready map[waitKey]*wait
	// unrecorded are the waits with a condition a user event satisfied that the database does not
	// have yet (WAIT_CONDITION_MATCHED)
	unrecorded map[waitKey]*wait
	// tombstones are the satisfied waits, by their DURABLE_ENTRY_SATISFIED's id
	tombstones map[waitKey]int64
	// byEventKey are the held waits with a condition on each user event key
	byEventKey map[string]map[waitKey]struct{}
}

// waitKey is a durable task's wait: the node of its log the wait is.
type waitKey struct {
	task uuid.UUID
	node int64
}

// wait is a durable task's wait on sleeps and user events, satisfied once each of its or-groups
// has a satisfied condition.
type wait struct {
	key        waitKey
	conditions []*waitCondition
	// registeredBy is the event that registered it
	registeredBy int64
	// satisfying: the decision to satisfy it has not been read back
	satisfying bool
}

type waitCondition struct {
	repov2.WaitCondition
	satisfied bool
	// event is the user event that satisfied it
	event *repov2.WaitEvent
	// recorded: its row has the match; recording: the match is decided and not read back
	recorded, recording bool
}

// waitRow is a wait condition as the database has it.
type waitRow struct {
	task         uuid.UUID
	node         int64
	kind         sqlcv2.V2WaitKind
	action       string
	orGroupID    uuid.UUID
	key          string
	expression   string
	eventKey     string
	eventScope   string
	matched      *repov2.WaitEvent
	sleepUntil   *time.Time
	registeredAt time.Time
	lastEventID  int64
}

// timer is a sleep condition's deadline; one whose wait is gone is skipped when it fires. The
// deadline is in unix nanoseconds, which keeps the heap's elements small and quick to compare.
type timer struct {
	at        int64
	key       waitKey
	condition int32
}

// groupKey is one concurrency group: a key of a strategy.
type groupKey struct {
	strategyID string
	key        string
}

// admission is what the concurrency strategies decided in one pass.
type admission struct {
	// admitted are the queued tasks every group of theirs has a slot for; byAction the same, by
	// action
	admitted map[*task]bool
	byAction map[string][]*task
	// filled are the tasks a group gave a slot this pass; the ones not assigned give them back
	filled []*task
	// cancelled are the tasks a strategy turned away
	cancelled []*task
}

// rateLimit is a key's limit and current window as the log last recorded them.
type rateLimit struct {
	limit  int32
	window time.Duration
	// defined: a RATE_LIMIT_PUT, a task defining the key, or the snapshot set the limit
	defined bool
	// definedBy is the event that set the limit
	definedBy   int64
	windowStart time.Time
	value       int32
	pausedUntil time.Time
	// pending are the units of the assignments not read back yet, by task; pendingWindows sums
	// them by window start, and latest is the last of those windows to start
	pending        map[uuid.UUID]repov2.AdmittedUnits
	pendingWindows map[int64]*pendingWindow
	latest         *pendingWindow
}

// pendingWindow is the units pending in one window of a rate limit.
type pendingWindow struct {
	start time.Time
	units int32
	// tasks counts the assignments in it: units can be zero
	tasks int
}

// picker finds each task's worker in one pass, over the reachable workers in id order.
type picker struct {
	workers []*worker
	heaps   map[demand]*workerHeap
	// taken counts the pass's assignments; openAt is the count each action was last found open
	// at, which holds until a slot is taken
	taken  int
	openAt map[string]int
	// heapArity is the arity of the heaps (dheap)
	heapArity int
}

// demand is what decides how a task that is not sticky ranks the workers: its action, slot type
// and desired labels (labelsKey).
type demand struct {
	actionID string
	slotType string
	labels   string
}

// workerHeap is a max-heap of the workers that run an action and that a label set allows, by the
// labels' rank of them, then free slots of one type, then position in id order.
type workerHeap struct {
	slotType string
	entries  dheap.Heap[heapEntry]
}

type heapEntry struct {
	w    *worker
	rank int
	// pos is the worker's position in id order; room its free slots when last looked at
	pos  int32
	room int32
}

// versionPause is a definition version's pause state as of the event that last set it (a
// snapshot's is as of event 0).
type versionPause struct {
	eventID int64
	paused  bool
	at      time.Time
	ttl     time.Duration
}

// inbound is what the partition has handed a namespace loop since the loop last took it.
type inbound struct {
	rows    []repov2.EventRow
	applied int64
}

// The pool (pool.go).

type PoolOpts struct {
	// OwnershipInterval is how often the process claims partitions, which also renews its lease,
	// checkpoints and reconciles its namespace loops, and how often it places new tenants. The
	// lease is three intervals.
	OwnershipInterval time.Duration
	// RollInterval is how often the roller looks at the owned partitions.
	RollInterval time.Duration
	Roll         repov2.RollPolicy
	// AckTimeout is how long an assignment may go without any report from its worker before the
	// scheduler doubts its delivery, and again before it requeues the task.
	AckTimeout time.Duration
	// HeartbeatTimeout is how long an UP worker may go without a heartbeat before the scheduler
	// downs it.
	HeartbeatTimeout time.Duration
	// WaitHorizon is how far ahead the scheduler holds durable waits on sleeps alone in memory; a
	// later one stays in the database until the horizon reaches it. Zero holds every wait.
	WaitHorizon time.Duration
	// MaxReassignments is how many times a task may be given up on short of a retry (an
	// unacknowledged assignment, a dead worker) before it is failed; a task may set a lower limit.
	MaxReassignments int32
	// TailInterval is how often the tail of a live partition runs as the backstop of the wake-ups.
	TailInterval time.Duration
	// TailPage is how many rows one tail read returns at most.
	TailPage int32
	// HeapArity is the arity of the scheduler's heaps (dheap); below 2 is dheap.DefaultArity.
	HeapArity int
}

// SchedulingPool owns this process's share of the v2 partitions and runs one partitionManager per
// owned partition. It is the v2 counterpart of v1's SchedulingPool of tenantManagers.
type SchedulingPool struct {
	repo      repov2.Repository
	pubsub    msgqueue.PubSub
	l         *zerolog.Logger
	opts      PoolOpts
	processID uuid.UUID

	mu         sync.Mutex
	owned      []repov2.Grant
	onChange   func(owned []repov2.Grant)
	partitions map[int16]*partitionManager

	// registered is set once the process row exists; only then is there anything to clean up
	registered atomic.Bool

	// finalizedDay is the UTC day the finalized view's partitions were last ensured for
	finalizedDay time.Time
}

// partitionCount is the install-time number of partitions (see v2_partition).
const partitionCount = 64

// One partition (partition_manager.go).

// catchUpWindow is how far below the horizon a namespace with no checkpoint starts its cursor: the
// most a partition allocates inside the ingest statement timeout at the reference load, with
// margin (design 4.4, step 5).
const catchUpWindow = 1 << 17

// partitionManager is the input side of one owned partition, from its claim to its release: the
// snapshot, the reader, the wake-up subscription, and the routing of rows to namespace loops.
type partitionManager struct {
	id int16
	// grant is the claim this manager runs under; a partition that changed hands and came back
	// gets a new manager under its new generation
	grant     repov2.Grant
	processID uuid.UUID
	repo      repov2.Repository
	pubsub    msgqueue.PubSub
	l         *zerolog.Logger
	opts      PoolOpts
	// writer writes the passes of the partition's namespaces
	writer *passWriter

	// tendMu keeps an upkeep pass and stop apart: stop deletes the process's consumer rows, which a
	// checkpoint finishing after it would write back
	tendMu  sync.Mutex
	stopped bool

	mu    sync.Mutex
	loops map[int64]*namespaceManager // by v2_tenant_namespace.id
	// reader is the partition's reader once its snapshot is taken (ready)
	reader *reader

	// ready is set once the partition's own snapshot is taken: only then can a namespace placed
	// later get a snapshot of its own and a cursor in the reader
	ready atomic.Bool

	wake *wakeups
	kick chan struct{}

	cancel context.CancelFunc
	done   chan struct{}
}

// The partition reader (reader.go).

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

// Wake-ups held for the namespaces (wakeups.go).

// wakeups holds the wake-up rows the partition's input loop has not handed on yet, by namespace.
// A namespace's wake-ups merge up to limit rows; past it the namespace holds no rows, only the note
// that its log must be read, and the wake-ups after that are absorbed: one read returns them all.
// What is held is bounded by the namespaces, and under load reads replace wake-ups, not add to them.
type wakeups struct {
	limit int

	mu   sync.Mutex
	held map[int64]*heldWakeups

	// ready holds a signal while something may be waiting to be taken
	ready chan struct{}
}

type heldWakeups struct {
	rows []repov2.EventRow
	// read is set once the rows were let go: the log has them, and everything after them
	read bool
}

// One namespace loop (namespace_manager.go).

// namespaceManager runs the scheduling loop of one namespace: it applies the rows its partition
// hands it to the scheduler and, once the reader has confirmed every event up to the snapshot's
// horizon, runs fenced passes for as long as this process owns the partition.
type namespaceManager struct {
	ns repov2.Namespace
	// grant is the claim of the namespace's partition every pass is fenced on
	grant     repov2.Grant
	processID uuid.UUID
	repo      repov2.Repository
	l         *zerolog.Logger
	opts      PoolOpts
	// writer is the partition's pass writer
	writer *passWriter

	sched *scheduler
	// horizon is the snapshot's position: the loop decides nothing before it has applied it
	horizon int64
	live    bool

	in *mailbox[inbound]
	// busy is set from a push of rows until the pass after them ends; a busy loop is handed no
	// rows, so what waits for it is bounded
	busy atomic.Bool
	// turnedAway: rows were kept from the loop while busy, so it calls onIdle once idle
	turnedAway atomic.Bool
	onIdle     func()
	// registered: a checkpoint has written this process's consumer row for the namespace
	registered bool
	// applied is the reader's confirmed position as of the last batch applied, which the
	// checkpoint writes
	applied atomic.Int64

	cancel context.CancelFunc
	done   chan struct{}
}

// warnWritten are the decisions worth a warning once they are written.
var warnWritten = map[repov2.EventKind]string{
	repov2.EventKindWorkerDown:   "v2 scheduler: worker down",
	repov2.EventKindTaskRequeued: "v2 scheduler: requeued an assignment no worker acknowledged",
}

// splitAssignments is how many assignments one write of a pass takes at most. A write's cost per
// decision grows with its size, and a namespace has one pass in flight, so a large pass goes out
// as several writes at once on the partition writer's loops.
const splitAssignments = 64

// The partition writer (pass_writer.go).

// maxWriteDecisions is how many decisions one write takes from the queue at most. Row-lock waits
// against the workers' reports grow with the write's size, and past about 20 a larger write gains
// no throughput.
const maxWriteDecisions = 20

// passWriters is how many writes a partition's writer has in flight at once: a write that waits on
// the database holds up only the passes it took, and the others go on in the remaining writes.
const passWriters = 10

var errWriterStopped = errors.New("the partition's writer has stopped")

// passWriter writes a partition's passes with passWriters loops on one queue. Each write takes every
// pass queued while its loop was busy, so a slower database means larger writes. A pass goes to
// whichever loop is free. The loops need no coordination: a namespace has one pass in flight, and
// different namespaces' passes touch different rows.
type passWriter struct {
	repo repov2.Repository
	in   chan *passRequest
	done chan struct{}
}

type passRequest struct {
	write  repov2.PassWrite
	result chan passResult
}

type passResult struct {
	written repov2.Written
	err     error
}

// Hand-offs between goroutines (mailbox.go).

// mailbox is what a producer has handed one consumer and the consumer has not taken yet. A put
// merges into whatever is waiting, so the producer neither blocks nor drops, and the consumer takes
// everything that arrived since its last take in one go.
type mailbox[T any] struct {
	mu      sync.Mutex
	waiting T
	// ready holds a signal while something may be waiting; a take that finds nothing is harmless
	ready chan struct{}
}

// Applying events (apply.go).

// handler applies one event row to the state (see handlers in scheduler.go).
type handler func(*scheduler, repov2.EventRow)

// finalStatuses is the status each final event kind gives a task.
var finalStatuses = map[repov2.EventKind]string{
	repov2.EventKindTaskCompleted: string(repov2.TaskFinalStatusCompleted),
	repov2.EventKindTaskFailed:    string(repov2.TaskFinalStatusFailed),
	repov2.EventKindTaskCancelled: string(repov2.TaskFinalStatusCancelled),
	repov2.EventKindTaskSkipped:   "SKIPPED",
}

// Durable waits (waits.go).

// noHorizon is the horizon of a table holding every wait.
var noHorizon = time.Unix(1<<62, 0)

// actionCreate is what a durable wait's result is keyed under, as in v1.
const actionCreate = string(sqlcv2.V2WaitActionCREATE)
