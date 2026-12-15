# V2 partition models

TLA+ models of the parts of the v2 engine where a wrong interleaving loses or duplicates work and tests rarely reach it: who owns a partition, what a scheduler writes after it lost one, how a new owner picks up the log, and what asynchronous commit can lose. TLC, the TLA+ model checker, explores every order in which a model's steps can happen and checks its rules in every state.

Each model has variants. A variant named `today` (or `today-*`) describes the code as it is and **breaks** a rule: that is a finding about the code, with the shortest path to it. A variant named `fixed`, `fix-*`, `keep-*` or `seal-lock*` describes a proposed change and **holds**. The other variants turn one part of a fix off, to show the fix needs it.

| Model | Question | Code it describes | Finding |
|---|---|---|---|
| `PartitionOwnership` | Can a batch commit for a partition its process no longer owns? | `pool.go`, `v2_claim_partitions`, `v2_assert_partition_owner` at `ad6cd8870` | No. The fence holds. |
| `OwnershipGeneration` | What does a scheduler write after it lost a partition, or lost it and claimed it back? | `namespace_manager.go`, `pass.go` at `0c0e6a67f`; `pool.go` at `ad6cd8870` | Cancels commit under the next owner, and a pass computed before the loss passes the fence. A claim generation plus fenced cancels closes both. |
| `LeaseLiveness` | Does every partition end up with a live owner that does its work? | `pool.go` reconcile, `v2_claim_partitions` at `ad6cd8870` | Not when a process owns partitions without polling them. A process whose claim fails no longer counts: the claim renews the lease. |
| `TailReader` | Can the reader move past an event it never delivered? | `reader.go`, `PollNamespaces` at `0c0e6a67f`; `eventLog` and `Pipeline.takeTransactionID` | Not for an event written through `eventLog`, which takes the transaction id first. Yes for a writer whose first statement is the event insert. |
| `Handover` | Does a new owner see every committed event? | `partition_manager.go`, `reader.go` at `0c0e6a67f`; `v2_seal_chunks` at `ad6cd8870` | Not after a graceful release. No row commits into a sealed chunk: the seal waits for inserts in flight and refuses later ones. |
| `AsyncCommit` | Is a worker's report accepted only for an assignment the database still has? | `pass.go`, `AssignTaskGuarded` at `0c0e6a67f`; `v2_lock_task` and `workerStatuses` in `ingest.go` | No. A report on a queued row is refused. But when a lost assignment was of a task its scheduler had loaded QUEUED, the next assignment gets the same attempt number, and the first worker's report is accepted for it. |

The scheduler files are in the pull requests stacked on this one; the commit after each file list is the one the model was last read against.

## Running it

TLC needs Java 11 or later and [`tla2tools.jar`](https://github.com/tlaplus/tlaplus/releases/tag/v1.7.4) 1.7.4, in this directory or named by `TLA2TOOLS_JAR`.

```sh
./check.sh              # every variant, about 90 s on 10 cores
./check.sh Ownership    # only the configs whose name contains the argument
```

`check.sh` runs each line of `expected.txt` and compares TLC's verdict with the expected one: `holds`, the name of the invariant that must break, or `temporal` for a liveness property. It fails when a variant that should hold breaks, and also when a `today` variant stops breaking, which means the model no longer describes the code or the code was fixed. To see a path, run one config by hand:

```sh
java -cp tla2tools.jar tlc2.TLC -config OwnershipGeneration.today-cancel.cfg OwnershipGeneration.tla
```

## Partition ownership

`PartitionOwnership.tla` is a TLA+ model of how v2 schedulers own partitions. It covers one partition P and two schedulers, A and B. TLC, the TLA+ model checker, explores every order in which the steps below can happen and checks its rule in every state it reaches.

### What the model stands for

| Model | Code |
|---|---|
| `owner` | `v2_partition.owner_process_id` |
| `live[s]` | `v2_process.expires_at > now()` for scheduler `s` |
| `believes[s]` | P is in `SchedulingPool.owned` |
| `writing[s]` | a batch that passed `v2_assert_partition_owner` holds P's row `FOR SHARE` |

| Step | Code |
|---|---|
| `Tick(s)` | one `reconcile` that gets all the way through: `v2_claim_partitions`, which renews the lease and claims (P has no owner or its owner expired, and the row is not locked), then `setOwned` |
| `LeaseExpires(s)` | the TTL passes with no successful claim. The scheduler goes on believing it owns P until a tick lists what it owns: the pool has no local deadline |
| `BeginWrite(s)` / `CommitWrite(s)` | a batch passes the fence, then commits. A batch the fence refuses (`V2P01`) changes nothing, so it is not a step |
| `ShutDown(s)` | `Start`'s stop function: `setOwned(nil)`, `ReleasePartitions`, `DeleteProcess` |

### Rules

- `FenceHolds`: a batch that passed the fence commits only while its process still owns P. **Holds**, 29 states.

Two schedulers can believe they own P at the same time: one whose lease expired believes it until its next tick lists what it owns. The partition row is the only authority, and the fence makes the stale belief harmless: the row names one owner, and the other's batch fails with `V2P01`.

### Breaking it

A passing rule only means something if the model can break it. Let the claim take a locked row, which is the claim without `SKIP LOCKED`: delete `/\ ~Locked` from `claim` in `Tick`. `FenceHolds` breaks in 4 steps: A claims P, A's lease expires, A's batch passes the fence, B claims P while the batch is in flight. The fence reads P's row, not the lease, so the row lock is what keeps a batch in flight safe.

### State chart

All reachable states, grouped by what they mean. The chart is drawn from TLC's state graph; redraw it when the model changes.

```mermaid
stateDiagram-v2
  s0: Nobody owns P
  s1: Owner live
  s2: Owner's lease expired
  s3: Owner live, fenced write in flight
  s4: Owner's lease expired, fenced write in flight
  [*] --> s0
  s0 --> s1: a scheduler's tick claims P
  s1 --> s0: the owner shuts down and hands P back
  s1 --> s2: the owner misses claims for 6 s
  s1 --> s3: the owner's batch passes the fence and locks P's row
  s2 --> s1: the owner's tick renews, or the other scheduler's tick claims P [no write in flight]
  s2 --> s4: the owner's batch passes the fence and locks P's row
  s3 --> s1: the owner commits the batch
  s3 --> s4: the owner misses claims for 6 s
  s4 --> s3: the owner's tick renews
  s4 --> s2: the owner commits the batch
```

"Owner" is the scheduler the database names in `owner_process_id`. In every state the other scheduler may still believe it owns P, from a takeover until its next tick; its batches fail the fence. A batch can pass the fence while the owner's lease has expired: the fence reads the row, and the row still names the owner until another claim takes it.

### What it leaves out

- Several partitions: fair share, `releaseExcess` and tenant placement.
- Separate steps within a tick: each `Tick` is one atomic step. In the code the renewal, the claim and the list are one statement, and `setOwned` follows it. The claim decides from its snapshot, which can predate a renewal the owner commits meanwhile, so it can take P from an owner that just renewed; the model's claim reads the lease as it is. The fence does not depend on the lease.
- Real time: the TTL is a single "lease expired" step.
- Chunks, sealing and the writer-side `PartitionCache`.
- Workers, and anything the scheduler sends outside the database.
- Shutdown interleaved with other steps: `ShutDown` is one step.

## Ownership generation

`OwnershipGeneration.tla` adds to the model above what the fence does not see: the scheduler's memory, a pass computed from it, and the cancels a pass runs after its batch. One partition P, two schedulers. The tick is two steps, the database half and `setOwned`, so a pass can run between them.

| Model | Code |
|---|---|
| `owner`, `live` | `v2_partition.owner_process_id`, `v2_process.expires_at > now()` |
| `gen` | `v2_partition.generation`, bumped by every claim; the fence compares it when the caller passes one |
| `listed[s]` | `reconcile` has claimed and listed, and has not run `setOwned` yet |
| `mgrGen[s]` | the partition manager, and the generation it was started under |
| `memv[s]`, `dbv` | how many commits for P the manager's memory reflects, and how many the database holds |
| `pass[s]`, `cancels[s]` | a pass waiting to be written; cancels waiting after its batch committed |

| Step | Code |
|---|---|
| `Claim(s)` | `reconcile`: `v2_claim_partitions`, which renews the lease, claims and returns the grants in one statement |
| `SetOwned(s)` | `setOwned`: the pool reports a change when a generation changed; the managers on the scheduler branch restart only when the set of owned ids changed |
| `Poll(s)` | the tail reader applies what others committed; reads are not fenced |
| `BuildPass(s)` | `namespaceManager.pass` decides from memory |
| `BeginWrite(s)`, `Refused(s)`, `CommitWrite(s)` | `WriteDecisions` (`pass.go:124`, `:528`): the fence passes or raises `V2P01` |
| `RunCancels(s)` | `cancel` (`pass.go:159`): its own transaction, guarded by the task's attempt only |
| `LeaseExpires(s)` | the TTL passes with no successful claim; nothing stops the scheduler's loops |

### Rules

- `FenceHolds`: a batch that passed the fence commits only while its process still owns P.
- `FreshDecisions`: a batch that passes the fence was computed from memory that has every commit for P.
- `OwnerOnlyWrites`: every write a scheduler commits for P commits while that scheduler owns P.
- `OneBeliever`: at most one scheduler believes it owns P. The three rules above do not need it.

| Variant | Generation | Fenced cancels | Result |
|---|---|---|---|
| `today-cancel` | no | no | `OwnerOnlyWrites` **breaks** in 8 steps |
| `today-regain` | no | yes | `FreshDecisions` **breaks** in 12 steps |
| `generation-only` | yes | no | `OwnerOnlyWrites` **breaks**: the two changes are needed together |
| `fixed` | yes | yes | the three rules **hold**, 60,772 states |
| `fixed-believers` | yes | yes | `OneBeliever` **breaks**: two schedulers can believe, and it does no harm |

`today-cancel`: A claims P and starts its manager; A's pass commits and has cancels to run; A misses heartbeats for the TTL; B claims P; A's cancels commit. The next owner then decides from memory that lacks them.

`today-regain`: A claims P and computes a pass; A stalls and its lease expires; B claims P and commits a batch; B's lease expires; A's next tick claims P again and `setOwned` sees the same ids, so the manager and its pass stay; the pass goes through the fence, because A owns P again. Worker slots, concurrency groups and rate limits are counted in memory only, so nothing in the batch re-checks them.

The second path needs the pass to be written before the reader has applied B's commits. In the code the reader keeps tailing while B owns P, so the window is one pass. What happens every time is narrower and is in the code, not the model: B deletes A's consumer row as a dead consumer's, and after the reclaim every checkpoint by A is refused.

A local deadline cannot replace the generation: a paused process runs no timer. The pool has none, and the design rests on the generation and the fence: every write for P, cancels included, has to pass the fence with the grant it was decided under.

The ownership branch has the generation in the schema, the claim, the fence and the pool's report. The `today` variants still describe the code: the managers and the pass on the scheduler branch do not carry the generation yet, and the cancels there are not fenced.

### What it leaves out

- Several partitions, chunks, and the reader's positions: memory is a counter.
- What a stale pass does to slots and limits: the rule is that it must not pass the fence.
- Pushes to dispatchers.


## Lease liveness

`LeaseLiveness.tla` asks whether every partition ends up with a live owner that is doing its work. It has four partitions (a stand-in for 64) and two or three schedulers, each ticking through `reconcile` one statement at a time.

| Model | Code |
|---|---|
| `live[s]` | `v2_process.expires_at > now()` |
| `owner[p]` | `v2_partition.owner_process_id` |
| `up[s]`, `pc[s]` | the process runs, and where its tick is |
| `seen[s]` | what the claim returned in this tick |
| `mem[s]` | `SchedulingPool.owned`: the partitions the process runs a manager for |

| Step | Code |
|---|---|
| `Heartbeat(s)` | with `LeaseInClaim` off only: a separate heartbeat that creates or renews the process row. The code has none |
| `Claim(s)` | `v2_claim_partitions`: renews the lease, then share = ceil(partitions / live schedulers); takes up to share − owned partitions with no owner or an expired owner, lowest ids first |
| `ClaimFails(s)` | with `LeaseInClaim` off only: the claim fails after the heartbeat renewed, and `reconcile` returns; `owned` stays as it was. With it on, a failed claim renews nothing and is not a step |
| `ReleaseExcess(s)` | `FairShare` counts the live rows again; above the share the process keeps `owned[:fair]`, releases the rest, then `setOwned` |
| `Expire(s)` | the TTL passes with no renewal |
| `Crash(s)`, `ShutDown(s)`, `Start(s)` | a process dies, hands its partitions back, or starts; bounded by `MaxChurn` |

### Rules

- `EventuallyServed`: from some point on, every partition is owned by a live process whose manager for it polls. Checked with weak fairness on every tick and on lease expiry.
- `OneManager`: no partition has a manager in two live processes.

| Variant | Fault and change | Result |
|---|---|---|
| `healthy` | none; processes join and leave | **holds**, 1,152 states |
| `today-b` | C's claim always fails; the claim renews the lease, so C never counts | **holds**, 162 states |
| `no-lease-in-claim` | as `today-b`, with a separate heartbeat that renews while the claim fails | **breaks**: A releases down to its share of two live rows and nobody takes the rest |
| `today-c` | C's partition loops never poll | **breaks**: C's partitions keep a live owner that makes no progress |
| `fix-c` | the lease is renewed only while every partition in `owned` polled within the TTL | **holds** |
| `fix-c-rejoin` | as `fix-c`, but the process drops `owned` when its lease lapses and ticks on | **breaks**: with nothing owned it renews, claims again and gets stuck again |
| `slow-rebalance` | assumption: a tick that starts or stops managers can outlast the TTL | **breaks**: each takeover is such a tick. Checks liveness only |

Deleting `\/ ~live2[owner[p]]` from `claimable` breaks `healthy`: a crashed process's partitions are never taken.

### What it leaves out

- Real time: the TTL is one step, and `slow-rebalance` assumes the slow tick instead of deriving it.
- Row locks in the claim, tenant placement and chunks.
- The claim's snapshot: a claim can take a partition from an owner whose renewal commits meanwhile, and until that owner's next tick both run a manager for it, so `OneManager` does not hold across that window in the code. The fence refuses the old owner's writes.
- The fence and batches in flight; `PartitionOwnership.tla` covers those.
- The order inside `ReleaseExcess`: the pool releases, then publishes the list with `setOwned`, and a lease that lapses between the two is not a state here. `OwnershipGeneration.tla` lets a lease lapse between a claim and `setOwned`.
- New process ids on restart: a name is reused only once nothing is left of it.


## Tail reader

`TailReader.tla` is a model of one namespace's cursor in the tail reader (`reader.go`) against writers that append to the partition's log.

| Model | Code |
|---|---|
| `nextId`, `nextXid` | the partition sequence; the database's xid counter |
| `wid[w]`, `wxid[w]`, `wst[w]` | one writer transaction: its event id, its xid, open, committed or aborted |
| `applied`, `readPos`, `pending` | `nsState` in `reader.go` |
| `xmin` | xmin of the poll's `pg_current_snapshot()` |
| `delivered` | the ids handed to the namespace's loop |
| `IdFirst` | the writers whose first statement is the event insert |

| Step | Code |
|---|---|
| `TakeXid(w)` | `Pipeline.takeTransactionID` (`pipeline.go`), which every append of `eventLog` queues ahead of the batch's first event, or a row lock that finds its row; without either, `heap_insert` of the event row |
| `TakeId(w)` | `InsertEvent` (`log.sql:9`): the id is the chunk table's default, `nextval` of the partition sequence |
| `Commit(w)` / `Rollback(w)` | the batch's implicit transaction ends |
| `PollSnapshot` | statement 1 of `PollNamespaces`: `pg_current_snapshot()` (`scheduler.go:202`) |
| `PollReread` | the re-read of `(applied, readPos]` (`scheduler.go:217`) |
| `PollNew` | the rows above `readPos`, one page (`scheduler.go:221`) |
| `PollBound` | `pg_current_xact_id()` (`scheduler.go:226`), then `advance` and the pending read (`reader.go:246-253`) |
| `WakeUp(w)` | `reader.observe` (`reader.go:147`) |

### Rules

- `NoSkippedEvent`: every committed event at or below `applied` has been delivered.
- `AppliedIsQuiet`: no transaction in flight holds an id at or below `applied`.

| Variant | Writers | Result |
|---|---|---|
| `fixed` | every writer takes its xid first: the code, for every event written through `eventLog` | both rules **hold**, 854,560 states |
| `id-first` | one writer may take its id first: an event insert that is the first statement of its transaction, without `eventLog` | `NoSkippedEvent` **breaks** in 14 steps |

The `id-first` run: the writer takes id 1 with no xid; another writer commits id 2; a poll reads id 2 and takes xid 2 as its bound; the first writer's insert then gets xid 3; the next poll's snapshot has xmin 3, clears the pending read and sets `applied` to 2; the first writer commits id 1. The same order was replayed on Postgres 17 with the schema and queries of `0c0e6a67f`: the writer had no xid while it held its id, and the reader moved past it.

Two edits each break `fixed`:

- Take the clearing snapshot after the re-read: move `xmin' = SnapshotXmin` from `PollSnapshot` to `PollNew`. `NoSkippedEvent` breaks in 14 steps.
- Use the snapshot's xmin as the bound: replace `bound |-> nextXid` with `bound |-> xmin` in `PollBound`. `AppliedIsQuiet` breaks in 13 steps.

### What it leaves out

- Chunks and the catch-up to a horizon: see the handover model.
- Several namespaces in one poll, and writers that append more than one event.
- Subtransactions and prepared transactions.
- A `nextval` that writes WAL assigns the xid first. The model lets an id-first writer always take its id first.

## Handover

`Handover.tla` is a model of one namespace's log on one partition while the partition changes owner. Writers take their xid before their id. Each rule the design could change is a constant.

| Model | Code |
|---|---|
| `cstate[c]`, `cfirst[c]` | `v2_stream_chunk.state` and `first_event_id` |
| `wchunk[w]` | the active chunk the writer's `PartitionCache` gave it |
| `ckpt` | the old owner's PRIMARY row in `v2_namespace_consumer`; `None` when deleted |
| `snap`, `startRow`, `hz` | `LoadSnapshot`: the events its views hold, the PRIMARY row it read, `last_value` |
| `rchunks` | `reader.chunks` |
| `applied`, `readPos`, `pending`, `horizon` | `nsState` |

| Step | Code |
|---|---|
| `Resolve`, `Begin`, `Insert`, `Commit` | a writer: cached chunk, xid, `InsertEvent` into that chunk's table, commit |
| `Roll` | `v2_activate_next_chunk` |
| `SealChunk(c)` | `v2_seal_chunks`: its `CREATE TRIGGER` waits for the transactions that inserted into the chunk; the trigger refuses later inserts |
| `Checkpoint(c)` | the old owner's `Checkpoint`: any position with no transaction in flight at or below it |
| `ReleasePartition` | `partitionManager.stop` (`partition_manager.go:78`), on shutdown and on a local self-fence |
| `LoadSnapshot`, `ReadHorizon`, `ListChunks`, `StartReader` | `partitionManager.tail` (`partition_manager.go:132-168`) |
| `PollSnapshot` to `PollBound` | `reader.poll`, including the horizon rule and `retain` |

| Constant | Today | Proposed |
|---|---|---|
| `Release` | `"delete"` | `"keep"` |
| `Fallback` (start with no PRIMARY row) | `"window"`: `Horizon - W` | `"oldestChunk"`: `first_event_id` of the oldest chunk in the first list |
| `Seal` | `"lock"`: an insert into a SEALED chunk is refused, and the seal waits for rows in flight in the chunk | `"lock"` |
| `ListBeforeSnapshot` | `FALSE` | `TRUE`: the first chunk list is read before the snapshot |
| `ListAllAbove` | `FALSE` | `TRUE`: a poll also lists every chunk above the highest it has listed, whatever its state |
| `RetainOnePoll` | `FALSE` | `TRUE`: a chunk that left the list is read for one more poll |

`Seal = "grace"` assumes what the grace period is for: every writer that resolved a chunk has ended before it is sealed.

### Rule

`NoLostEvent`: every committed event at or below the new reader's `applied` is in the owner's snapshot or was delivered by its reader.

| Variant | Differs from | Result |
|---|---|---|
| `today-graceful` | all constants as today | **breaks** in 10 steps |
| `keep-checkpoint` | `Release = "keep"`, the three list rules on, `Seal = "grace"` | **holds**, 10,816,886 states |
| `keep-checkpoint-list-after-snapshot` | `ListBeforeSnapshot = FALSE` | **breaks** in 19 steps |
| `keep-checkpoint-list-tail-only` | `ListAllAbove = FALSE` | **breaks** in 20 steps |
| `keep-checkpoint-drop-same-poll` | `RetainOnePoll = FALSE` | **breaks** in 27 steps |
| `no-checkpoint-oldest-chunk` | `Release = "delete"`, `Fallback = "oldestChunk"` | **holds**, 5,369,707 states |
| `sealed-late-insert-checkpoint`, `-window`, `-oldest-chunk` | `Seal = "none"` under each start rule | **break** in 19, 19 and 11 steps |
| `seal-check` | the insert refuses a SEALED chunk, the seal does not wait | **breaks** in 19 steps |
| `seal-wait` | the seal waits for rows in flight; nothing refuses a later insert | **breaks** in 19 steps |
| `seal-lock`, `seal-lock-oldest-chunk` | `Seal = "lock"` | **hold**, 13,249,920 and 6,558,147 states |

What each breaking run shows:

- `today-graceful`: a writer holds id 1; another id is allocated; the PRIMARY row is deleted; the snapshot is taken; the writer commits; the cursor starts at `Horizon - W` = 1.
- `list-after-snapshot`: a writer commits into a closing chunk after the snapshot, and the chunk is sealed before the first chunk list is read.
- `list-tail-only`: a chunk opens, takes a row and is sealed between two list reads, so it is never listed.
- `drop-same-poll`: a row commits and its chunk is sealed between a poll's reads and its chunk list; `retain` drops the chunk unread.
- `sealed-late-insert-*` and `seal-check`: a row inserted before the seal commits after it.
- `seal-wait`: a writer with a stale cached chunk inserts after the seal.

The oldest-chunk start needs two things: no row commits into a SEALED chunk, and the three list rules. The three list findings are narrow in time: each needs a seal, at least the grace period after a roll, to land inside startup or inside one poll.

To break a variant that holds, change one constant to its "today" value, or delete the `wid[w] > c` line from `Checkpoint`: `keep-checkpoint` then breaks in 10 steps.

### What it leaves out

- Several namespaces: the window is counted in ids of the whole partition.
- The paths where no PRIMARY row exists although release keeps it: a namespace placed after the claim, and an owner that dies before its first checkpoint once its tick has deleted its predecessor's row (`pool.go:230`). They take the fallback.
- Real time: the grace period, the statement timeout and the cache refresh are enabling conditions, not clocks.
- Paging of the new-row read and wake-ups: see the tail reader model.
- A restart of `tail` after a failed poll, standbys, and a late checkpoint from the old owner.
- One poll's bound, chunk list and Go bookkeeping are a single step.


## Asynchronous commit

`AsyncCommit.tla` models one task, two workers and a database that can lose its last unflushed commits. A pass that only assigns commits with `synchronous_commit = off` and then pushes the assignment, so a worker can hold an assignment the database no longer has.

| Model | Code |
|---|---|
| `db` | the task's `v2_active_runs` row: status, `retry_count + internal_retry_count`, `worker_id` |
| `flushed` | the same row as of the last WAL flush, which is what a crash leaves |
| `mem` | the owning scheduler's in-memory task: state, attempt, `bump`, worker |
| `execs` | every assignment message a worker received; the worker runs each one |
| `accepted` | the messages for which a report was accepted |

| Step | Code |
|---|---|
| `Assign(w)` | one pass: `AssignTaskGuarded` (QUEUED on the decision's attempt), commit without waiting for the flush, push, apply the returned TASK_ASSIGNED to memory |
| `Requeue` | the acknowledgement window passes: `RequeueTaskGuarded` (ASSIGNED on that attempt), attempt + 1, synchronous commit |
| `WalFlush` | the WAL writer flushes what asynchronous commits left |
| `Lose` | Postgres crashes and recovers to its last flush |
| `Reload` | `tail()` stops the loops and loads a fresh snapshot; a task loaded QUEUED gets `bump` |
| `Report(e, to)` | `StartTask` or a worker's final report: `v2_lock_task` with the attempt and the statuses ASSIGNED and RUNNING (`workerStatuses`). A refused report is not a step |

### Rules

- `NoGhostAccept`: a report is accepted only when the row's current assignment is that worker and that attempt.
- `NoDoubleAccept`: two different assignment messages are never both accepted.
- `NoOrphan`: the scheduler never acts on a memory that says ASSIGNED while the row says QUEUED.

| Variant | What it changes | Result |
|---|---|---|
| `today` | nothing: a report needs ASSIGNED or RUNNING | `NoGhostAccept` **breaks** in 6 steps: a bumped assignment (attempt 1) is lost, the reload bumps again, attempt 1 goes to W2, W1's report is accepted |
| `no-status-guard` | a report needs no status | **breaks** in 3 steps: assign attempt 0 to W1, crash, W1's report is accepted on a QUEUED row |
| `sync-bump` | no status needed, and a bumping assignment waits for its flush | **breaks** as `no-status-guard` |
| `fixed` | `today`, and a bumping assignment waits for its flush | **holds**, 568 states |
| `no-bump` | `fixed` without the bump | **breaks** in 5 steps: attempt 0 is handed out twice |
| `no-reload` | `fixed`, the owner keeps its memory after a crash | `NoOrphan` **breaks** in 2 steps; no decision passes its guard again |
| `at-least-once` | `fixed`, checks `RunsOnceDespiteLoss` | **breaks** by design: after a loss the task body runs twice, and only the second run's reports are accepted |

The `today` and `no-status-guard` paths come from the model and the code; no database was crashed to replay them.

### What it leaves out

- The ownership fence and a takeover by another process.
- Retries after a failed attempt, worker-down verdicts and the second push after TASK_ASSIGNMENT_LOST.
- Durable tasks and their invocation count.
- Failover to a replica that is behind, which can lose synchronous commits too.
- Event ids handed out again after a crash.
