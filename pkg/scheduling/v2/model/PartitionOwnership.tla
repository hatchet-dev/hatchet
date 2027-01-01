---- MODULE PartitionOwnership ----
\* Ownership fence for one partition across two schedulers (pool.go, v2_claim_partitions, v2_assert_partition_owner).
\* DB state: owner_process_id (owner), generation (gen), v2_process.expires_at (live).
\* Go state: SchedulingPool.owned grant (grant), in-flight batch grant (batch).
EXTENDS Naturals
CONSTANTS A, B, None, MaxGen
Procs == {A, B}
VARIABLES owner, gen, live, grant, batch, writing,
          overtaken   \* another process claimed the partition after this batch was decided

Init ==
    /\ owner = None /\ gen = 0
    /\ live = [s \in Procs |-> FALSE]
    /\ grant = [s \in Procs |-> 0]
    /\ batch = [s \in Procs |-> 0]
    /\ writing = [s \in Procs |-> FALSE]
    /\ overtaken = [s \in Procs |-> FALSE]

\* Fenced batches hold the partition row FOR SHARE; claims use FOR UPDATE SKIP LOCKED.
Locked == \E s \in Procs : writing[s]

\* reconcile: v2_claim_partitions renews the lease, claims if unowned/expired and unlocked,
\* bumps generation, and updates SchedulingPool.owned.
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

\* Lease expires without renewal; the scheduler keeps its cached grant until the next tick.
LeaseExpires(s) ==
    /\ live[s]
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<owner, gen, grant, batch, writing, overtaken>>

\* v2_delete_expired_processes: fails while P is locked (NOWAIT); ON DELETE SET NULL clears owner.
DeleteExpired(s) ==
    /\ owner = s /\ ~live[s] /\ ~Locked
    /\ owner' = None
    /\ UNCHANGED <<gen, live, grant, batch, writing, overtaken>>

\* Snapshot the cached grant when deciding a batch.
Decide(s) ==
    /\ grant[s] # 0 /\ batch[s] = 0
    /\ batch' = [batch EXCEPT ![s] = grant[s]]
    /\ overtaken' = [overtaken EXCEPT ![s] = owner # s \/ gen # grant[s]]
    /\ UNCHANGED <<owner, gen, live, grant, writing>>

\* v2_assert_partition_owner: pass and lock FOR SHARE if owner and generation match, else fail (V2P01).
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

\* Graceful shutdown: wait for loops, clear owned, release partition, delete process row.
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

\* Any batch past the fence commits only while its process still owns the partition uninterrupted.
FenceHolds == \A s \in Procs : writing[s] => owner = s /\ ~overtaken[s]
====
