# v2 scheduler: the scheduler-topic contract

Wire types: `pkg/scheduling/v2/contract/contract.go` is the source of truth for every struct below.

Draft. Written against the prototype in hatchet-private PR 35 (`v2/prototype`, `c90209dc6`):
`pkg/scheduling/v2`, `pkg/repository/v2/{messages,outbox,scheduler}.go`.

## Goal

The namespace scheduler is a deterministic state machine whose only inputs are messages and whose
only outputs are messages:

```
Step(state, batch) -> (state', decisions)
```

It never reads Postgres and never writes the event log or a view. Its decisions go to the layer
that owns writes (the gRPC / dispatcher layer), which appends them to the log, projects them onto
the views, and, in the same transaction, tells the scheduler what happened through the scheduler
topic. The scheduler learns the outcome of its own decisions the same way it learns everything
else.

```
          scheduler topic                       decision topics
  writers ---------------> [ scheduler core ] ----------------> writers
     ^      facts + outcomes                     decisions          |
     |                                                              |
     +------ append event + project views + emit scheduler msg <----+
                         (one transaction)
```

This is a change from the prototype's head, where the scheduler pass writes `TASK_ASSIGNED`, the
active-row projection and the durable invocation itself (`QueueAssignments`, `QueueRequeues`). It
is close to the prototype's first design (`767fafa72`, see `hack/v2/REPORT.md`, "Update, same
day"), which measured ~5.2 ms hop-corrected p50 against 6.23 ms for the head. The head's WAL saving
came mostly from making the outbox unlogged, which this design keeps.

## The loop, end to end

1. A writer commits a fact (task created, worker up, task started, ...) as an event plus its
   projection, and inserts a scheduler-topic message in the same batch, with the event id as the
   message's version.
2. The scheduler pass consumes a batch of those messages, runs `Step`, and inserts its decisions as
   messages on decision topics. The pass's only writes are: the fence, `v2_consume_outbox`, and the
   decision inserts. All three are on unlogged or lock-only state, so the pass can always commit
   asynchronously and writes no WAL beyond the fence's row lock.
3. A writer consumes a decision, checks it against the log with a guard, and either:
   - applies it: appends the event (`TASK_ASSIGNED`, `TASK_REQUEUED`, ...), projects it, and emits
     the resulting fact back on the scheduler topic (step 1 again), or
   - refuses it: emits `decision_rejected` on the scheduler topic carrying the task's current
     state as the log has it.
4. The core reconciles: an applied decision is confirmed by the fact that comes back; a refused one
   is replaced by the state in the rejection.

Consequences:

- **No write-outcome signal.** In the previous draft the shell fed guard failures back into the
  core. Here outcomes are messages, so the shell's only inputs to the core are `Now` and the
  server-epoch signal.
- **No rollback of core state.** The pass cannot be refused by a guard, because it writes nothing a
  guard protects. A pass that fails (connection lost, fence V2P01) is retried or abandoned; the
  core's state is the result of the batch whether or not its decisions were stored, and a lost
  decision is handled like any other lost message (below).
- **Double assignment is prevented by the log, not by the fence.** Two schedulers that both believe
  they own a namespace (a takeover racing a slow old owner) can both emit `assign` for the same
  task; the writer's guard admits the first and rejects the second. The fence stays, but as an
  efficiency measure, not the safety property.

## Shape of the scheduler

```
              scheduler topic                    shell signals: Now, epoch changed
                     |                                   |
                     v                                   v
   shell:  wake-up / table read -> dedupe by row id -> Batch{Seq, Now, Msgs, Signals} -> record
                                                            |
                                                            v
   core:            Step(state, Batch) -> (state', []Decision)     // pure
                                                            |
                                                            v
   shell:  one pipeline: fence + v2_consume_outbox(msgs) + insert decision messages
           async commit, then publish wake-ups for the decision rows
```

The unit of determinism is the batch: `decide` runs once per batch, so batch boundaries and `Now`
are recorded with the messages.

## Inputs: the scheduler topic

### Envelope

```go
// Envelope is the payload of every row on a scheduler topic.
type Envelope struct {
    V    uint16      `json:"v"`    // contract version of Body for this Kind
    Kind MessageKind `json:"kind"`

    // The core applies a message only if Version is greater than the last version it applied
    // for Entity. Equal or lower is a duplicate or a stale delivery and is a no-op.
    Entity  EntityRef `json:"entity"`
    Version int64     `json:"version"`

    // Set on messages a writer emits while applying or refusing a decision.
    Decision *DecisionID `json:"decision,omitempty"`

    Trace map[string]string `json:"trace,omitempty"` // carried through, never read by the core

    Body json.RawMessage `json:"body"`
}
```

The outbox row id is not an ordering key (identity values are taken before commit and wake-ups
from different publishers arrive unordered). It is the dedupe key for redelivery and what
`v2_consume_outbox` deletes by.

### Versions

| Entity  | Version | Why it is monotonic |
|---------|---------|----------------------|
| task    | the id of the log event the message was written with (`currval` of the partition sequence, as `InsertOutboxMessage` already does) | Every writer of a task takes `v2_lock_task` before it allocates from the partition sequence (CACHE 1), so a task's event ids follow its commit order. This now includes the scheduler's own decisions, because their events are written by a writer like any other |
| worker  | listener session id: a UUIDv7 minted when a listener connects | Process ids are not ordered; this fixes a late `worker_down` from an old stream deleting a worker that reconnected to the same process |
| config  | `v2_task_config.revision` | Bumped under the row lock by registration |
| process | `v2_process.started_at` | A process id is never reused |

### Ordering guarantees

- Per entity: total, by `Version`. Any delivery order and any number of duplicates give the same
  state.
- Across entities: none. Within one batch the core must not depend on message order (sort
  inputs by entity before applying if a rule ever needs it).
- `task_finalized` is terminal; the core keeps a tombstone keyed by task id with its version, so a
  late `task_created` is dropped. Tombstones age out by event id, not wall time.

### Message kinds

Each body carries everything the core decides on; the core never resolves a reference.

| Kind | Entity | Emitted by, in the transaction that | Body |
|------|--------|-------------------------------------|------|
| `task_created` | task | ingest appends TASK_CREATED | action_id, slot_type, priority, attempt, waiter; later: queue, concurrency and rate-limit keys, labels, sticky, schedule_timeout_at, config_id + revision |
| `task_assigned` | task | the dispatcher applies an `assign` decision (TASK_ASSIGNED) | decision, attempt, worker session |
| `task_started` | task | the dispatcher writes the worker's first report (TASK_STARTED / row to RUNNING) | attempt |
| `task_requeued` | task | a writer applies a `requeue` decision (TASK_REQUEUED) | decision, attempt |
| `task_finalized` | task | the dispatcher or API finalizes | status, attempt, undelivered waiter |
| `decision_rejected` | task | a writer's guard refuses a decision | decision, code (V2T01/02/03), current: {status, attempt, worker} or "not active" |
| `worker_up` / `worker_down` | worker | the dispatcher on listener connect / disconnect | session, process_id, durable_process_id, actions, slots |
| `process_gone` | process | the process sweeper | process_id, to each namespace with a worker on it |
| `config_upsert` | config | registration | the fields the core uses |
| `snapshot_begin` / `_item` / `_end` | namespace | the hydrator | epoch; items carry entities with their versions |

Every fact a writer emits while applying a decision (the last column of the decision table under
Outputs: `task_retry_scheduled`, `task_held`, and so on) is an input kind too, with the same
envelope and version rule.

`decision_rejected` is versioned by the task's current `last_event_id`, so a rejection that
describes an older state than the core already has is dropped by the ordinary version rule.

## Outputs: decisions

### Decision identity

```go
type DecisionID struct {
    Owner uuid.UUID `json:"owner"` // the scheduler's ownership session: minted at takeover (UUIDv7)
    Seq   int64     `json:"seq"`   // batch sequence number within the session
    Index int32     `json:"i"`     // position within the batch
}
```

Deterministic given the recorded input: `Owner` is fixed at takeover and is part of the snapshot
input, `Seq` and `Index` follow from the batch sequence. A rejection or confirmation naming
another `Owner` comes from a previous owner's decision; the core does not look it up, it applies
the carried state through the version rule.

### Every decision is a log write

Every decision the scheduler makes becomes an event in the log, written by the writer layer; none
is applied by the scheduler, and none is delivery-only. Sending something to a worker is an
effect of the event, done by the writer after the event commits.

```go
// Decision is the payload of every message the scheduler emits.
type Decision struct {
    V        uint16       `json:"v"`
    Kind     DecisionKind `json:"kind"`
    ID       DecisionID   `json:"id"`
    TenantID uuid.UUID    `json:"tenant_id"`
    Namespace string      `json:"namespace"`
    TaskID   uuid.UUID    `json:"task_id"`

    // The precondition, stated by the scheduler so the writer does not interpret anything: the
    // writer locks the task (v2_lock_task) and applies the decision only if the row matches.
    Expect struct {
        Statuses []string `json:"statuses"`
        Attempt  int32    `json:"attempt"`
    } `json:"expect"`

    Body json.RawMessage `json:"body"` // per kind: worker, new attempt, reason, wait data, ...
}
```

| Decision | Event(s) the writer appends | Expect | Fact emitted back |
|----------|-----------------------------|--------|-------------------|
| `assign` | TASK_ASSIGNED (3) | QUEUED, HELD, RATE_LIMITED or BACKING_OFF, attempt n | `task_assigned`; then the writer sends to the worker |
| `requeue` (ack timeout, worker or process gone) | TASK_REQUEUED (10) | ASSIGNED, attempt n | `task_requeued` |
| `schedule_retry` (task failed, retries left) | TASK_RETRY_SCHEDULED (9) | per failure report | `task_retry_scheduled` (with retry_after) |
| `time_out` (execution timeout) | TASK_TIMED_OUT (11), then finalize | ASSIGNED or RUNNING, attempt n | `task_finalized` or `task_retry_scheduled` |
| `schedule_time_out` | TASK_SCHEDULE_TIMED_OUT (12), finalize | QUEUED / HELD / RATE_LIMITED | `task_finalized` |
| `hold` / `release` (concurrency) | TASK_CONCURRENCY_HELD / _RELEASED (14/15) | QUEUED / HELD | `task_held` / `task_released` |
| `rate_limit` | TASK_RATE_LIMITED (13) | QUEUED | `task_rate_limited` |
| `cancel` (concurrency strategy, parent cancelled) | TASK_CANCELLED (7), finalize | any active | `task_finalized` |
| `resolve_wait` | WAIT_SATISFIED (21) or SLEEP_ELAPSED (24), plus TASK_QUEUED / CANCELLED / SKIPPED by action, or DURABLE_ENTRY_SATISFIED (31) for a durable node | WAITING, or the durable log at the node | the resulting fact; for a durable node the writer then sends it to the task's stream |
| `fire_cron` / `fire_schedule` | TASK_CREATED (1) for a new task, cron row advanced | cron `next_fire_at` / schedule row present | `task_created` |

The writer's contract, the same for every kind:

1. Consume the decision, lock, check `Expect`, append the event(s), project, and insert exactly
   one scheduler-topic message: the resulting fact on success, `decision_rejected` with the
   row's current state on a mismatch. All in one batch with the consume, so a decision has exactly
   one effect and exactly one answer.
2. Effects outside the database (sending to a worker or a durable stream) happen only after
   commit.
3. The writer makes no decision of its own: it does not pick workers, compute attempts, evaluate
   expressions or choose an action. If it needs to, the decision is missing a field.

`hold`, `release` and `rate_limit` are decisions whose only purpose is visibility (the UI and
OLAP see why a task waits). They are the obvious candidates for batching or for being dropped if
their volume matters; correctness does not depend on them, since the core holds that state.

### Routing

Which process consumes a decision is a routing choice, not part of the contract above:

- `assign` goes to `v2_dispatch.<worker's process>`, so the process that appends TASK_ASSIGNED is
  the one holding the worker's stream and can send right after commit. Routing it anywhere else
  costs a second hop for the same result.
- `resolve_wait` for a durable node goes to `v2_dispatch.<durable stream's process>` for the same
  reason.
- Everything else goes to a per-partition decision topic, `v2_decide.<partition>`, consumed by the
  writer layer under a pgoutbox exclusive lease. These decisions must not depend on any particular
  worker's process being alive, since that is often the reason they exist.

If the routed-to process is gone, its dispatch messages are lost or swept; the core's deadline on
the pending decision covers that (below), and the retry of an `assign` is a new decision under a
new attempt.

### Speculative state in the core

Between emitting a decision and hearing its outcome, the core holds it as pending:

- `assign`: the task leaves its queue and the slot is reserved, state `assign_pending{decision,
  attempt, worker}`. `task_assigned` moves it to `assigned`; `decision_rejected` puts the task in
  whatever state the rejection carries (back in the queue, or gone) and frees the slot.
- `requeue`: the slot is freed immediately (the worker is presumed gone or silent), the task is
  `requeue_pending` and is not reassigned until `task_requeued` or a rejection arrives. Assigning
  before the requeue is in the log would give the next writer's guard a stale attempt.

Deadlines on pending decisions cover loss of the decision message itself (the writer's process
died before consuming it, or a server restart emptied the unlogged table):

- `assign_pending` past the ack timeout: emit `requeue`. The writer's guard resolves both cases. If
  the `assign` was never applied, the task is still QUEUED and the guard refuses
  the requeue with that state, which the core applies (the task is QUEUED again). If it was
  applied, the requeue proceeds.
- `process_gone` for the process of a pending or applied `assign`: the same `requeue`, without
  waiting for the deadline.

That replaces `ListUnacked`, `ListLiveProcesses`, `deliveryInDoubt` and `keepWaiting` with
messages and deadlines. The "silence alone never requeues" rule from the prototype is kept by
making the ack deadline long when the worker and its process are known to be up, as `keepWaiting`
does today; that is a pure function of core state and `Now`.

## Time

The core never reads a clock. Each batch carries `Now`, chosen by the shell and recorded, clamped
to be non-decreasing. The shell asks the core for its next deadline and schedules a batch then,
instead of a fixed `Tick`; a batch with no messages is valid input.

## Takeover and outbox loss

The core starts from a snapshot. To keep it outbox-fed:

1. On takeover or on an epoch change the shell publishes `hydrate_request{epoch}` and buffers
   whatever arrives on the topic.
2. The hydrator reads the views in one REPEATABLE READ transaction (today's `LoadNamespace`) and
   writes `snapshot_begin{epoch, owner}`, the items, `snapshot_end{epoch}`.
3. The core resets on `snapshot_begin` and starts deciding after `snapshot_end`, applying buffered
   messages through the version rule.

Snapshot items carry the log's view of each task, which now is the whole truth about decisions:
a task the old owner assigned is ASSIGNED in the snapshot if and only if a writer applied the
decision. Decisions in flight from the old owner land later as `task_assigned` or
`decision_rejected` and are reconciled by version. The prototype's restart `bump` is still needed
for a writer-side reason (an assignment the dispatcher committed asynchronously may be lost after
the worker received it) and becomes a flag on `snapshot_begin`.

A cheaper first step that keeps determinism: the shell reads the views itself and hands the result
to the core as the snapshot input, recorded. Only the outbox-only property is weaker.

## Core rules

- Queue order is `(priority desc, task_id asc)`; UUIDv7 makes this creation order, independent of
  arrival order.
- Never let map iteration order reach a decision: sorted iteration or an explicit cursor in state.
- Worker ties break on worker id.
- An unknown `Kind`, or a `V` newer than the core understands, stops the namespace and alerts.
  Producers only emit a new kind or version once every live scheduler's `v2_process.version`
  supports it.

## What changes in the prototype

- `QueueAssignments` / `QueueRequeues` move out of `SchedulerRepository` into the writer that
  consumes decisions; their guards (`LockTask` with status and attempt) stay as they are, but a
  refusal becomes a `decision_rejected` message in a separate small batch instead of a failed
  batch. `InsertAssignment`'s read of the row and input moves with them.
- `namespaceManager.handle` loses `unacknowledged`, `ListUnacked`, `ListLiveProcesses`, `dirty`
  reloads after a refused write, and `AsyncCommit`'s special case for requeues (the pass is always
  async now).
- The dispatcher's assignment consumer writes `TASK_ASSIGNED`, projects it, emits `task_assigned`,
  and then sends to the worker. That is one more batch on the critical path than the head, the
  cost the first design measured.
- `workerRepository` mints listener sessions; `SchedulerMessage` becomes `Envelope` + per-kind bodies.

## Open questions

1. **Latency of the extra dispatcher batch.** The report's two designs are within each other's
   intervals; worth re-measuring on Linux with the unlogged outbox before deciding it is free.
2. **`task_assigned` as its own message.** It could be folded into `task_started` (acceptance
   implied by the first report), saving a message per task, at the cost of the core not knowing
   the TASK_ASSIGNED event's version until the worker speaks. The deadline logic above works
   either way.
3. **Visibility-only decisions** (`hold`, `release`, `rate_limit`): write every transition, batch
   them, or drop them.
4. **Hydrator now, or shell-read snapshot first.**
5. **Recording batches to the log** for offline replay: valuable, costs WAL per pass; behind a flag.
