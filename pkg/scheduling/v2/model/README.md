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
| `LeaseExpires(s)` | the TTL passes with no successful heartbeat. `reconcile` returns early on a failed heartbeat or claim, so `owned` does not change |
| `BeginWrite(s)` / `CommitWrite(s)` | a batch passes the fence, then commits. A batch the fence refuses (`V2P01`) changes nothing, so it is not a step |
| `ShutDown(s)` | `Start`'s stop function: `setOwned(nil)`, `ReleasePartitions`, `DeleteProcess` |

## Rules

- `FenceHolds`: a batch that passed the fence commits only while its process still owns P. **Holds.**
- `OneBeliever`: at most one scheduler believes it owns P. **Breaks**, in 3 steps: A claims P; A misses heartbeats for the TTL; B claims P. A still has P in `owned` and its `OnOwnershipChange` callback never fires, so anything A does for P outside a fenced transaction continues.

## Running it

TLC needs Java 11 or later and [`tla2tools.jar`](https://github.com/tlaplus/tlaplus/releases) (checked with 1.7.4). From this directory:

```sh
java -jar tla2tools.jar -config PartitionOwnership.cfg PartitionOwnership.tla
```

TLC searches breadth-first and stops at the first broken rule, printing the shortest path to it. Today that is `OneBeliever` and the 3-step path above. To check `FenceHolds` on its own, remove `OneBeliever` from the `INVARIANT` line in the `.cfg`; TLC then visits all 29 reachable states and reports no error.

A passing rule only means something if the model can break it. Delete `/\ ~Locked` from `claim` in `Tick`, which is the claim without `SKIP LOCKED`, and `FenceHolds` breaks in 4 steps: A claims P, A's lease expires, A's batch passes the fence, B claims P while that batch is in flight.

## State chart

All reachable states, grouped by what they mean. Red states break `OneBeliever`. The chart is drawn from TLC's state graph; redraw it when the model changes.

```mermaid
stateDiagram-v2
  s0: Nobody owns P
  s1: Owner live
  s2: Owner's lease expired
  s3: Owner live, fenced write in flight
  s4: Owner's lease expired, fenced write in flight
  s5: Owner live, other scheduler still thinks it owns P
  s6: Owner's lease expired, other scheduler still thinks it owns P
  s7: Nobody owns P, a scheduler still thinks it does
  [*] --> s0
  s0 --> s1: a scheduler's tick claims P
  s1 --> s0: the owner shuts down and hands P back
  s1 --> s2: the owner misses heartbeats for 6 s
  s1 --> s3: the owner's batch passes the fence and locks P's row
  s2 --> s1: the owner's heartbeat succeeds again
  s2 --> s4: the owner's batch passes the fence and locks P's row
  s2 --> s5: the other scheduler's tick claims P [owner's lease expired, no write in flight]
  s3 --> s1: the owner commits the batch
  s3 --> s4: the owner misses heartbeats for 6 s
  s4 --> s2: the owner commits the batch
  s4 --> s3: the owner's heartbeat succeeds again
  s5 --> s1: the other scheduler's tick finds it lost P
  s5 --> s6: the owner misses heartbeats for 6 s
  s5 --> s7: the owner shuts down and hands P back
  s6 --> s5: the other scheduler's tick claims P [owner's lease expired, no write in flight] or the owner's heartbeat succeeds again
  s7 --> s1: a scheduler's tick claims P
  s7 --> s5: a scheduler's tick claims P
  s5 --> s3: the other scheduler's tick finds it lost P
  s6 --> s4: the other scheduler's tick finds it lost P
  classDef breaks fill:#ffecee,stroke:#e72e3b,stroke-width:2.5px,color:#cd2834
  class s5 breaks
  class s6 breaks
```

"Fenced write in flight" is drawn only where nobody else believes they own P, because only there does a write in flight block a claim.

## What it leaves out

- Several partitions: fair share, `releaseExcess` and tenant placement.
- Separate statements within a tick: each `Tick` is one atomic step.
- Real time: the TTL is a single "lease expired" step.
- Chunks, sealing and the writer-side `PartitionCache`.
- Workers, and anything the scheduler sends outside the database.
- Shutdown interleaved with other steps: `ShutDown` is one step.
