package v2

import (
	"container/list"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/scheduling/v1/concurrency"
)

// The types of the in-memory scheduler. Their behaviour is in scheduler.go (the overview),
// apply.go (events), decide.go (decisions) and the files named after each policy.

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
	// slotTypes counts each action's queued tasks by slot type; a task counts under each type it
	// requests
	slotTypes map[string]map[string]int
	// backoff are the retried tasks waiting for their retryAt, outside their queues
	backoff map[uuid.UUID]*task
	// restores are the evicted tasks whose log has moved on, to be queued again
	restores map[uuid.UUID]struct{}
	// tombstones are the final tasks, by their final event's id
	tombstones map[uuid.UUID]int64

	// workers are the UP workers by topic, the key their events arrive under; byID is the same
	// workers by their public id, the key tasks hold them by (task.workerID, task.slotWorker)
	workers map[uuid.UUID]*worker
	byID    map[uuid.UUID]*worker
	// gone are the downed workers by topic, by their WORKER_DOWN's id
	gone map[uuid.UUID]int64

	// unrouted are the satisfied entries whose task has no routable durable stream yet
	unrouted []delivery

	// groups are the concurrency groups with a task in them; bySlot finds a task by its slot
	groups map[groupKey]*concurrency.Group
	bySlot map[int64]*task
	// rateLimits and pauses are by rate limit key and by definition version
	rateLimits map[string]*rateLimit
	pauses     map[uuid.UUID]versionPause

	// waits are the durable waits held in memory, by task then node: every wait on a user event,
	// and the sleeps due before waitsUntil, which is kept waitHorizon ahead of now (zero: all)
	waits       map[uuid.UUID]map[int64]*wait
	timers      timers
	waitsUntil  time.Time
	waitHorizon time.Duration
	// ready are the satisfied waits whose DURABLE_ENTRY_SATISFIED has not been read back
	ready map[waitKey]*wait
	// unrecorded are the waits with a condition a user event satisfied that the database does not
	// have yet (WAIT_CONDITION_MATCHED)
	unrecorded map[waitKey]*wait
	// waitTombstones are the satisfied waits, by their DURABLE_ENTRY_SATISFIED's id
	waitTombstones map[waitKey]int64
	// eventWaits are the held waits with a condition on each user event key
	eventWaits map[string]map[waitKey]struct{}

	ackTimeout       time.Duration
	heartbeatTimeout time.Duration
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
	// slots is what the task needs free on its worker: units by slot type (the version's slot
	// request rows); durable: the task keeps a durable log
	slots    map[string]int32
	durable  bool
	priority int32
	state    taskState
	pending  pendingKind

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
	// id is the worker's public handle (v2_worker.id): what assignments, the views and the
	// dispatcher name. topic is its topic in the log (v2_worker.topic_id): what its events arrive
	// under. The scheduler keeps the worker under both (scheduler.workers, scheduler.byID).
	id    uuid.UUID
	topic uuid.UUID
	// processID holds the worker's action stream, Nil while only its durable stream is up
	processID        uuid.UUID
	durableProcessID *uuid.UUID
	actions          map[string]struct{}
	labels           map[string]repov2.WorkerLabel
	// max and used are the worker's slots by slot type
	max         map[string]int32
	used        map[string]int32
	lastEventID int64
	// lastHeartbeatAt is the newest inserted_at of its UP and HEARTBEAT events, seeded with the
	// instant the loop went live, or a timeout before it for a worker loaded UP on a dead process
	// (stale), which the first pass then downs
	lastHeartbeatAt time.Time
	stale           bool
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

// timer is a sleep condition's deadline; one whose wait is gone is skipped when it fires.
type timer struct {
	until     time.Time
	key       waitKey
	condition int
}

// timers is a min-heap of timers by deadline.
type timers []timer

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
}

// demand is what decides how a task that is not sticky ranks the workers: its action, its slot
// demand (slotsKey) and its desired labels (labelsKey).
type demand struct {
	actionID string
	slots    string
	labels   string
}

// workerHeap is a max-heap of the workers that run an action and that a label set allows, by the
// labels' rank of them, then free units over the slot types the demand requests, then position in
// id order.
type workerHeap struct {
	slots   map[string]int32
	entries []heapEntry
}

type heapEntry struct {
	w    *worker
	rank int
	// pos is the worker's position in id order; room its free units over the demand's slot types
	// when last looked at
	pos  int
	room int64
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
