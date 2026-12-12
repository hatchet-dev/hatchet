# Partition ownership model

`PartitionOwnership.tla` is a TLA+ model of how v2 schedulers own partitions. It covers one partition P and two schedulers, A and B. TLC, the TLA+ model checker, explores every order in which the steps below can happen and checks two rules in every state it reaches.

## What the model stands for

| Model | Code |
|---|---|
| `owner` | `v2_partition.owner_process_id` |
| `live[s]` | `v2_process.expires_at > now()` for scheduler `s` |
| `believes[s]` | P is in `SchedulingPool.owned` |
| `writing[s]` | a batch that passed `v2_assert_partition_owner` holds P's row `FOR SHARE` |

| Step | Code |
|---|---|
| `Tick(s)` | one `reconcile` that gets all the way through: `HeartbeatProcess`, then `v2_claim_partitions` (P has no owner or its owner expired, and the row is not locked), then `setOwned` |
| `SelfFence(s)` | the local lease deadline passes (send time of the last successful heartbeat, plus the TTL, minus a margin): `setOwned(nil)`, which stops the partition's loops. The model lets it happen at any time, which only adds runs |
| `LeaseExpires(s)` | the TTL passes with no successful heartbeat. Allowed only once `s` has dropped P: the database sets `expires_at` after the heartbeat was sent, so the local deadline passes first |
| `BeginWrite(s)` / `CommitWrite(s)` | a batch passes the fence, then commits. A batch the fence refuses (`V2P01`) changes nothing, so it is not a step |
| `ShutDown(s)` | `Start`'s stop function: `setOwned(nil)`, `ReleasePartitions`, `DeleteProcess` |

## Rules

- `FenceHolds`: a batch that passed the fence commits only while its process still owns P. **Holds.**
- `OneBeliever`: at most one scheduler believes it owns P. **Holds.**

## Running it

TLC needs Java 11 or later and [`tla2tools.jar`](https://github.com/tlaplus/tlaplus/releases) (checked with 1.7.4). From this directory:

```sh
java -jar tla2tools.jar -config PartitionOwnership.cfg PartitionOwnership.tla
```

TLC visits all 27 reachable states and reports no error. When a rule breaks, TLC stops and prints the shortest path to the broken state.

A passing rule only means something if the model can break it. Two edits each break one:

- Let the lease expire before the local deadline, as if the margin were too small: delete `/\ ~believes[s]` from `LeaseExpires`. `OneBeliever` breaks in 3 steps: A claims P, A's lease expires, B claims P while A still believes it owns P.
- Let the claim take a locked row, which is the claim without `SKIP LOCKED`: delete `/\ ~Locked` from `claim` in `Tick`. `FenceHolds` breaks in 5 steps: A claims P, A's batch passes the fence, A's deadline passes, A's lease expires, B claims P while the batch is in flight. Dropping ownership does not stop a batch already past the fence, so the row lock is still what keeps it safe.

## State chart

All reachable states, grouped by what they mean. The chart is drawn from TLC's state graph; redraw it when the model changes.

```mermaid
stateDiagram-v2
  s0: Nobody owns P
  s1: Owner live
  s2: Owner live, owner has dropped P
  s3: Owner live, fenced write in flight
  s4: Owner's lease expired, owner has dropped P
  s5: Owner live, owner has dropped P, fenced write in flight
  s6: Owner's lease expired, owner has dropped P, fenced write in flight
  [*] --> s0
  s0 --> s1: a scheduler's tick claims P
  s1 --> s0: the owner shuts down and hands P back
  s1 --> s2: the owner's local deadline passes: it drops P
  s1 --> s3: the owner's batch passes the fence and locks P's row
  s2 --> s0: the owner shuts down and hands P back
  s2 --> s1: the owner's heartbeat succeeds again
  s2 --> s4: the owner misses heartbeats for 6 s
  s3 --> s1: the owner commits the batch
  s3 --> s5: the owner's local deadline passes: it drops P
  s4 --> s1: the other scheduler's tick claims P [owner's lease expired, no write in flight] or the owner's heartbeat succeeds again
  s5 --> s2: the owner commits the batch
  s5 --> s3: the owner's heartbeat succeeds again
  s5 --> s6: the owner misses heartbeats for 6 s
  s6 --> s3: the owner's heartbeat succeeds again
  s6 --> s4: the owner commits the batch
```

"Owner" is the scheduler the database names in `owner_process_id`. In every state at most one scheduler believes it owns P, and only the owner.

## What it leaves out

- Several partitions: fair share, `releaseExcess` and tenant placement.
- Separate statements within a tick: each `Tick` is one atomic step.
- Real time: the TTL is a single "lease expired" step, and `SelfFence` is atomic. In the code, stopping the partition's loops takes time, and the margin has to cover it.
- Chunks, sealing and the writer-side `PartitionCache`.
- Workers, and anything the scheduler sends outside the database.
- Shutdown interleaved with other steps: `ShutDown` is one step.
