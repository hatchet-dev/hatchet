---- MODULE PartitionOwnership ----
\* Ownership of one v2 partition P by two schedulers (pkg/scheduling/v2/pool.go, v2_claim_partitions,
\* v2_assert_partition_owner).
\* Database side: v2_partition.owner_process_id and generation (owner, gen), v2_process.expires_at (live).
\* Go side: the grant in SchedulingPool.owned (grant), and a batch decided under a grant (batch).
EXTENDS Naturals
CONSTANTS A, B, None, MaxGen
Procs == {A, B}
VARIABLES owner, gen, live, grant, batch, writing,
          overtaken   \* another process claimed P since this batch was decided

Init ==
    /\ owner = None /\ gen = 0
    /\ live = [s \in Procs |-> FALSE]
    /\ grant = [s \in Procs |-> 0]
    /\ batch = [s \in Procs |-> 0]
    /\ writing = [s \in Procs |-> FALSE]
    /\ overtaken = [s \in Procs |-> FALSE]

\* A fenced batch holds the row FOR SHARE until it commits; the claim's FOR UPDATE SKIP LOCKED skips it.
Locked == \E s \in Procs : writing[s]

\* pool.go reconcile: ClaimPartitions (v2_claim_partitions: renews or re-creates the process row,
\* claims when P has no owner or the owner's row expired and no batch holds P's row, bumps the
\* generation of what it claims, and returns the grants the process holds, in one statement), then
\* setOwned. A grant can be out of date from the next step on: the fence checks it.
Tick(s) ==
    LET live2 == [live EXCEPT ![s] = TRUE]
        claim == owner # s /\ (owner = None \/ ~live2[owner]) /\ ~Locked
        owner2 == IF claim THEN s ELSE owner
        gen2 == IF claim THEN gen + 1 ELSE gen
    IN /\ gen2 <= MaxGen
       /\ live' = live2
       /\ owner' = owner2
       /\ gen' = gen2
       /\ grant' = [grant EXCEPT ![s] = IF owner2 = s THEN gen2 ELSE 0]
       /\ overtaken' = [t \in Procs |-> overtaken[t] \/ (claim /\ t # s)]
       /\ UNCHANGED <<batch, writing>>

\* No successful claim for the TTL (3 x OwnershipInterval = 6 s): a stall, a GC pause, the database
\* unreachable. The scheduler goes on believing it owns P until a tick lists what it owns.
LeaseExpires(s) ==
    /\ live[s]
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<owner, gen, grant, batch, writing, overtaken>>

\* v2_delete_expired_processes locks P with NOWAIT only if the expired process owns it.
\* ON DELETE SET NULL clears the owner without changing what either scheduler believes.
DeleteExpired(s) ==
    /\ owner = s /\ ~live[s] /\ ~Locked
    /\ owner' = None
    /\ UNCHANGED <<gen, live, grant, batch, writing, overtaken>>

\* The scheduler decides a batch from its state of P and keeps the grant it decided under.
Decide(s) ==
    /\ grant[s] # 0 /\ batch[s] = 0
    /\ batch' = [batch EXCEPT ![s] = grant[s]]
    /\ overtaken' = [overtaken EXCEPT ![s] = owner # s \/ gen # grant[s]]
    /\ UNCHANGED <<owner, gen, live, grant, writing>>

\* v2_assert_partition_owner is the batch's first statement. Otherwise it raises V2P01 and the batch
\* rolls back.
BeginWrite(s) ==
    /\ batch[s] # 0 /\ ~writing[s]
    /\ IF owner = s /\ gen = batch[s]
       THEN writing' = [writing EXCEPT ![s] = TRUE] /\ UNCHANGED batch
       ELSE batch' = [batch EXCEPT ![s] = 0] /\ UNCHANGED writing
    /\ UNCHANGED <<owner, gen, live, grant, overtaken>>

CommitWrite(s) ==
    /\ writing[s]
    /\ writing' = [writing EXCEPT ![s] = FALSE]
    /\ batch' = [batch EXCEPT ![s] = 0]
    /\ UNCHANGED <<owner, gen, live, grant, overtaken>>

\* Start's stop function: cancel and wait for the loops, setOwned(nil), ReleasePartitions, Processes().Delete.
ShutDown(s) ==
    /\ live[s] /\ ~writing[s]
    /\ grant' = [grant EXCEPT ![s] = 0]
    /\ batch' = [batch EXCEPT ![s] = 0]
    /\ owner' = IF owner = s THEN None ELSE owner
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<gen, writing, overtaken>>

Next == \E s \in Procs :
    \/ Tick(s) \/ LeaseExpires(s) \/ DeleteExpired(s)
    \/ Decide(s) \/ BeginWrite(s) \/ CommitWrite(s) \/ ShutDown(s)

\* A batch that passed the fence commits only while its process still owns P, and no other process
\* has owned P since the batch was decided.
FenceHolds == \A s \in Procs : writing[s] => owner = s /\ ~overtaken[s]
====
