---
name: verify-v2-partition-models
description: Check a change to v2 partition ownership, the scheduler's write path, the tail reader, chunk sealing or asynchronous commit against the TLA+ models in pkg/scheduling/v2/model. Use when a change touches pkg/scheduling/v2 (pool.go, partition_manager.go, namespace_manager.go, reader.go), pkg/repository/v2 (pass.go, ownership.go, scheduler.go, pipeline.go, any writer that appends an event), or the v2_partition, v2_process, v2_namespace_consumer and v2_stream_chunk functions in sql/schema/v2.sql.
---

# Verify the v2 partition models

The v2 engine keeps worker slots, concurrency groups and rate limits in one scheduler's memory per partition. That is only correct while three promises hold: one scheduler writes for a partition at a time, a new owner sees every committed event, and a worker's report is accepted only for an assignment the database still has. A break loses or duplicates customer work, and it needs a pause, a crash or a takeover at the wrong moment, which tests rarely produce. The models in `pkg/scheduling/v2/model` check every order of those steps.

`pkg/scheduling/v2/model/README.md` describes each model: what every variable and step stands for in the code, the rules, and what is left out. Read the section for the model you touch before you change anything.

## Does my change touch verified code?

| Model | Covers | Last read against |
|---|---|---|
| `PartitionOwnership` | `pkg/scheduling/v2/pool.go` (`reconcile`, `setOwned`, `Start`'s stop function); `v2_claim_partitions`, `v2_assert_partition_owner`, `v2_heartbeat_process`, `v2_release_partitions` in `sql/schema/v2.sql` | `ad6cd8870` |
| `OwnershipGeneration` | `pool.go` (`reconcile`, `setOwned`); `namespace_manager.go` (`pass`); `pkg/repository/v2/pass.go` (`WriteDecisions`, `queueFence`, `cancel`) | `0c0e6a67f`; `pool.go` at `ad6cd8870` |
| `LeaseLiveness` | `pool.go` (`reconcile`, `releaseExcess`, `FairShare`); `v2_claim_partitions` | `ad6cd8870` |
| `TailReader` | `pkg/scheduling/v2/reader.go` (`poll`, `advance`, `observe`); `PollNamespaces` in `pkg/repository/v2/scheduler.go`; `Pipeline.AssignTransactionID`; every writer that appends an event (`wakeup.append`) | `0c0e6a67f` |
| `Handover` | `partition_manager.go` (`tail`, `stop`, `catchUpWindow`); `reader.go` (`poll`, `retain`); `LoadSnapshot`; `PartitionCache`; `v2_activate_next_chunk`, `v2_seal_chunk`, `v2_checkpoint_namespace` | `0c0e6a67f`; `PartitionCache` and `v2_seal_chunk` at `ad6cd8870` |
| `AsyncCommit` | `pass.go` (`onlyAssigns`, `SetSynchronousCommit`); `AssignTaskGuarded`, `RequeueTaskGuarded` in `pkg/repository/sqlcv2/tasks.sql`; `v2_lock_task` and its callers (`StartTask`, `finalize`, `retry`); the `bump` on a task loaded QUEUED in `scheduler.go` | `0c0e6a67f` |

The scheduler files are in the pull requests stacked on the ownership one. If the commit in the last column is not an ancestor of your branch, diff the covered files against it before you trust a pass.

The pool has no local lease deadline: the partition row is the only authority on ownership, and a scheduler's list of grants can be out of date until its next tick, which the fence makes harmless. Every constant a `fixed`, `fix-*`, `keep-*` or `seal-lock*` variant turns on is a proposal, unless a `today` variant of the same model turns it on too.

## Run the check

```sh
pkg/scheduling/v2/model/check.sh            # every variant, about 90 s
pkg/scheduling/v2/model/check.sh Handover   # only configs whose name contains the argument
```

It needs Java 11 or later and `tla2tools.jar` 1.7.4 from the TLA+ releases page, in the model directory or named by `TLA2TOOLS_JAR`. `JAVA` overrides the java binary.

`check.sh` runs each line of `expected.txt` and prints `ok` or `FAIL`. A line expects either `holds`, the invariant that must break, or `temporal` for a liveness property. Variants named `today` describe the current code and are expected to break: they are open findings. The check is green when every variant gives its expected verdict.

To see a path, run one config with TLC by hand (the README has the command) and read the result with the pstack `/pstack-statechart` skill, which tells each violation as its shortest path in plain words.

## When your change touches covered code

1. Decide what the change does to the model, from the code and not from the check's result:
   - It changes nothing the model describes: say so and run the check.
   - It changes a step: a step that was one indivisible action is now two, a check moved, a new path writes for a partition. Update the model so each step again points at code a reviewer can open, and keep one indivisible step in the code as one step in the model.
   - It fixes a finding: the `today` variant must now describe the fixed code. Change that variant's constants or the spec, expect `holds` in `expected.txt`, and keep a variant that turns the fix off and still breaks.
2. Run the check.
3. Judge each `FAIL`:
   - A variant that should hold breaks. Replay TLC's path against the code, one step per action. If a step cannot happen in the code, the model is wrong: fix the model and say what was wrong. If every step can happen, it is a bug in the change: report the path in the code's words and the harm in one sentence. Do not weaken the rule or the model to get a pass.
   - A `today` variant stops breaking. Either the model no longer describes the code, or the finding was fixed. Find out which before you touch `expected.txt`.
4. A pass on a model you edited proves nothing until you have seen it fail: break the new step the way the rule guards against (remove the new check, reorder the new statement), confirm the check reports it, then undo the break.
5. Update the README section, the table above, and the commit in its last column. Move that commit forward only after you have confirmed the model describes the covered code at the new commit.

## What a pass does not cover

- A pass is about the model: two schedulers, one partition (four in `LeaseLiveness`), two or three writers, a handful of events. It says nothing about the Go code's own bugs, timing, or load.
- Real time is not modelled. Leases, grace periods and timeouts are single steps.
- Each README section ends with what that model leaves out. Namespace moves between partitions, standbys, and failover of Postgres to a replica are in none of them.
