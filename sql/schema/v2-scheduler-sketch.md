# v2 scheduler: outbox-only input, and match conditions in the scheduler

Working sketch against `sql/schema/v2.sql` (branch `belanger/v2-schema-scaffold`). Not a decision record.

## Where the schema already stands

The schema already says the scheduler is one single-threaded loop per `(tenant_id, namespace)`,
owned through partition ownership (`v2_claim_partitions`, fenced by `v2_assert_partition_owner`),
woken by messages on `v2_scheduler_topic(tenant, namespace)` in the private unlogged
`v2_outbox_message`. It also says `v2_wait_condition` matching is single-threaded per namespace
and done by the scheduler. Two things keep it from being outbox-only today:

| The scheduler still reads                                   | Why                                    |
|-------------------------------------------------------------|----------------------------------------|
| `v2_active_tasks_view` (namespace_idx)                      | Takeover rebuild of queues/slots/timers |
| `v2_wait_condition` (namespace_idx, event_key_idx)          | Takeover rebuild of open waits          |
| `v2_task_config`, `v2_concurrency_strategy`, `v2_rate_limit` | Config cache misses and rebuild         |
| `v2_worker`, `_action`, `_label`, `_slot_config`, `v2_process` | Worker/slot state and liveness       |
| `v2_cron_trigger` (due_idx), `v2_scheduled_trigger`         | "Fire due crons on tick"                |
| `v2_tenant_partition`                                       | Which namespaces on my partitions are live |

## Problem 1: the scheduler is fed only by the outbox

### Shape

Split the scheduler into a pure core and an I/O shell:

```
outbox msgs --> [ core: Apply(state, msg) -> decisions ] --> writer (one txn per batch)
                         ^ timers (own clock)                  v2_assert_partition_owner
                                                               v2_consume_outbox
                                                               events + view updates
                                                               v2_dispatch.<process> messages
```

The core never touches Postgres. The writer only writes, plus the guard reads that are part of
the write transaction (`v2_lock_task`, owner assert, consume). Everything the core knows came in
as a message or is a timer it set itself.

### Message catalog (namespace topic)

Every message carries the task's `last_event_id` (or the entity's revision) so the core can apply
"newer only" the same way the views do; this also absorbs wake-ups delivered out of order across
producers.

| Message                     | Producer                     | Carries |
|-----------------------------|------------------------------|---------|
| `TASK_SCHEDULABLE`          | ingest (create), scheduler-adjacent writers (retry, requeue, resume) | every scheduling input on the active row: action_id, queue, priority, sticky, desired worker/labels, concurrency keys/max runs, rate limit keys/units, batch key, schedule_timeout_at, retry_after, config_id + revision |
| `TASK_STARTED`              | dispatcher                   | task id, attempt (clears ack timeout, sets execution timer) |
| `TASK_FINALIZED`            | dispatcher / API (cancel)    | task id, status, attempt, output ref (also feeds TASK_COMPLETION waits, see P2) |
| `CONFIG_UPSERT` / `CONFIG_DELETE` | registration txn       | the full config row at that revision (pause state included) |
| `CONCURRENCY_STRATEGY_UPSERT`, `RATE_LIMIT_UPSERT` | API | full row |
| `WORKER_UPSERT`             | dispatcher on register / label or slot change / pause | worker id, process id, actions, labels, slot config |
| `WORKER_GONE`               | dispatcher on disconnect; process sweeper for dead dispatchers | worker ids |
| `CRON_UPSERT` / `CRON_DELETE`, `SCHEDULE_UPSERT` / `SCHEDULE_DELETE` | API | full row; scheduler keeps a timer heap |
| `WAIT_REGISTERED`, `USER_EVENT` | see P2                   | |
| `REBUILD_BEGIN` / `REBUILD_END` | hydrator (below)         | epoch |

Note `WORKER_GONE` from the sweeper is new: today liveness is a join to `v2_process.expires_at`,
which the core cannot do. `v2_sweep_processes` (or the job that calls it) has to publish a
`WORKER_GONE` per affected namespace before deleting the process row.

Timers replace every poller: schedule timeout, ack timeout, execution timeout, retry backoff,
sleeps, cron and one-off schedules all live in one heap in the core.

### Takeover and rebuild (the real decision)

pgoutbox semantics are "delete on consume", and `v2_outbox_message` is unlogged, so the outbox
cannot be replayed from the start and is empty after a Postgres crash or failover. Something has
to turn durable state back into messages. Three options:

1. **Hydrator publishes a snapshot into the topic (recommended).** On takeover (or when
   `pg_postmaster_start_time()` changes), the scheduler shell asks a hydrator to rebuild the
   namespace. The hydrator, a separate component (ingest or jobs process), reads the views and
   writes `REBUILD_BEGIN(epoch)`, one message per active task / open wait / config / worker /
   cron / schedule / rate limit, then `REBUILD_END(epoch)`. The core resets on BEGIN, applies
   everything, and starts making decisions after END. Live messages that race the scan are
   harmless because of the `last_event_id` rule. The core stays DB-free; the DB is still read at
   takeover, just not by the scheduler. Fits the unlogged outbox as is.
2. **Make the scheduler topic a retained log.** Logged table, messages kept until a scheduler
   checkpoint, consumer cursor instead of delete. Truly outbox-only, but it puts WAL back on the
   hottest insert, needs commit-ordered cursors (identity order is not commit order), and needs
   the scheduler to write snapshots somewhere: it trades the reason the outbox is unlogged.
3. **Feed the scheduler from the partition's event log instead of an outbox.** The partition
   log is already durable and per partition, which is the ownership unit. Same commit-order
   cursor problem as 2, and it couples the scheduler to the chunk lifecycle. Mentioned for
   completeness.

Recommendation: 1. Its open edges:

- **Message size at rebuild.** ~1M active durable tasks per namespace is ~1M messages. Batch
  them (one message holds N tasks) and stream them in pages; the core does not need them one by
  one.
- **Config cache miss in steady state.** A `TASK_SCHEDULABLE` naming a config revision the core
  has not seen (the `CONFIG_UPSERT` wake-up was lost or is behind): park the task and publish a
  `CONFIG_REQUEST` to the hydrator, which answers with `CONFIG_UPSERT`. No DB read in the core.
- **Lost wake-ups.** NATS carries the message; the shell's fallback is a periodic read of
  `v2_outbox_message` for its topics. That read is of the outbox itself, which is in bounds.

### Schema changes this implies

- Add `REBUILD_*`, `CONFIG_REQUEST` and the topic for hydrator requests (`v2_hydrate`, consumed
  by the jobs process); document payload shapes next to `v2_outbox_message`.
- Drop "the scheduler's tick: due crons" from the comment on `v2_cron_trigger_due_idx`; the index
  becomes the hydrator's scan. Same for `v2_tenant_partition_partition_active_idx`.
- `v2_sweep_processes` publishes `WORKER_GONE`.
- Every write path that changes a scheduling input of an active task also inserts a
  `TASK_SCHEDULABLE` (the rule to enforce in the view controllers).

## Problem 2: match conditions move into the scheduler

### Today (v1)

Matching is SQL in `pkg/repository/match.go` (~1.6k lines): `processEventMatchesForTarget` lists
`v1_match_condition` rows by event key and resource hint, evaluates CEL in Go, saves satisfied
conditions with `FOR UPDATE`, then creates/queues/cancels/skips tasks and creates follow-up
matches. Callers: task controller over MQ (`handleProcessUserEventMatches`,
`ProcessInternalEventMatches`), a sleep poller (`ProcessDurableSleeps`), the dispatcher
(`RegisterSignalMatchConditions`), and task finalization paths in `task.go`.

### Target

A pure package, e.g. `pkg/scheduling/v2/match`, owned by the namespace core:

```go
type Matcher struct {
    byEventKey map[string][]*cond      // USER_EVENT
    byWaitFor  map[uuid.UUID][]*cond   // TASK_COMPLETION
    sleeps     timerHeap               // SLEEP
    byTask     map[uuid.UUID]*wait     // task -> or-groups and the data collected so far
}

func (m *Matcher) Register(c WaitRegistered)
func (m *Matcher) OnUserEvent(e UserEvent) []Resolution
func (m *Matcher) OnTaskFinalized(f TaskFinalized) []Resolution
func (m *Matcher) OnTimer(now time.Time) []Resolution
func (m *Matcher) Drop(taskID uuid.UUID)   // task cancelled or finalized while waiting
```

A `Resolution` is (task id, action, aggregated data, satisfied condition ids, durable node id).
Semantics are ported from v1 as is (`SaveSatisfiedMatchConditions` in `sqlcv1/matches.sql`):
conditions are bucketed by action; within an action it is AND across `or_group_id` and OR within
a group; the wait resolves as soon as any action has all its groups satisfied, with precedence
SKIP > CANCEL > CREATE > QUEUE > CREATE_MATCH; the data passed on is that of the satisfied
conditions of the winning action. CEL is evaluated over the event body. The v1 tests
(`match_data_test.go`, `match_scope_test.go`) port to table tests on the pure package.

Inputs, all on the namespace topic:

- `WAIT_REGISTERED`: from task creation whose config has `wait_conditions`, from a durable
  `WaitFor` / sleep (via the dispatcher), from DAG step spawn. Written in the same transaction as
  the `v2_wait_condition` rows and the `WAIT_REGISTERED` event.
- `USER_EVENT`: ingest appends `USER_EVENT_RECEIVED` and publishes key, scope and body to the
  namespace topic. (Trigger-style fan-out through `v2_task_config_event_trigger` /
  `v2_event_filter` stays in ingest: that creates runs, it does not resolve waits.)
- `TASK_FINALIZED`: the same message that releases slots also resolves TASK_COMPLETION waits.
- Sleeps: the core's timer heap. `ProcessDurableSleeps` and its poller go away.

Output, in the scheduler's write batch: owner assert, consume, `WAIT_SATISFIED` events with the
contributed data, delete the wait's `v2_wait_condition` rows, then by action: `QUEUE` flips the
active row to QUEUED and the core enqueues it directly (no outbox round trip, it is the core's own
decision); `CANCEL` / `SKIP` finalize; for a durable node, `DURABLE_ENTRY_SATISFIED` plus a message
on the task's `v2_dispatch.<process>` topic.

### Gaps found in `v2_wait_condition`

- **No scope / resource hint.** v1 matches on `event_resource_hint`; v2 has no column for it.
  Add `scope text` and include it in `v2_wait_condition_event_key_idx`.
- **Partial satisfaction is lost on takeover.** The table comment says rows are deleted on
  satisfy and the aggregate lives in the scheduler's memory. With two or-groups, satisfying
  group A and then losing the scheduler leaves only group B's rows: the rebuild cannot tell that A
  existed and was satisfied, nor recover A's data. Either keep rows until the whole wait resolves
  with a `satisfied_event_id bigint` (the data is in that event), or have the hydrator replay the
  task's `WAIT_SATISFIED` events. The first is simpler and keeps the hydrator a plain scan.
- **Event bodies for CEL.** The core must evaluate expressions without reading the log, so
  `USER_EVENT` must carry the body inline. Bodies over the 64 KiB event inline cap are a
  `PAYLOAD` reference in the log; for the outbox message either raise the inline cap (the table
  is unlogged, so this costs memory and not WAL) or have ingest skip publishing the body when the
  namespace has no expression conditions on that key, which it cannot know cheaply. Proposal:
  always inline up to a hard cap (1 MiB), reject larger user events with expression waits.
- **Cross-namespace completion waits.** `TASK_COMPLETION` assumes the waited-on task finalizes
  on the same namespace topic. A child spawned into another namespace needs its finalize
  published to the waiter's namespace topic too. Decide whether that is allowed at all.
- `CREATE` in `v2_wait_action`: v2 tasks exist before they wait (status WAITING), so `CREATE`
  looks like a v1 leftover from TRIGGER matches. Confirm and drop, or document what it means now.
  v1's `CREATE_MATCH` (chain a second wait after the first resolves) has no v2 counterpart; in v2
  that is the core registering the next wait itself on resolution, so it needs no enum value.
- **Rows are per action, so partial state matters more.** Because v1 resolves per action bucket,
  a task with QUEUE groups and a CANCEL group carries independent partial progress in each; the
  takeover gap above applies to every bucket.

## Suggested order

1. Pure `match` package with v1 semantics and ported tests (no dependencies on the rest).
2. Message catalog as Go types next to `sqlcv2`, payload shapes documented in the schema.
3. Core `Apply` loop with timers, driven by recorded message traces in tests.
4. Hydrator and the rebuild protocol.
5. Writer batch (guards, consume, events, views, dispatch messages).
