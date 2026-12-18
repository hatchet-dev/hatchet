---- MODULE PartitionOwnership ----
\* Ownership of one v2 partition P by two schedulers (pkg/scheduling/v2/pool.go, v2_claim_partitions,
\* v2_assert_partition_owner).
\* Database side: v2_partition.owner_process_id (owner), v2_process.expires_at (live).
\* Go side: SchedulingPool.owned (believes). A fenced batch holds the partition row FOR SHARE.
CONSTANTS A, B, None
Procs == {A, B}
VARIABLES owner, live, believes, writing

Init ==
    /\ owner = None
    /\ live = [s \in Procs |-> FALSE]
    /\ believes = [s \in Procs |-> FALSE]
    /\ writing = [s \in Procs |-> FALSE]

\* A fenced batch holds the row FOR SHARE until it commits; the claim's FOR UPDATE SKIP LOCKED skips it.
Locked == \E s \in Procs : writing[s]

\* pool.go reconcile: ClaimPartitions (v2_claim_partitions: renews or re-creates the process row,
\* claims when P has no owner or the owner's row expired and no batch holds P's row, and returns what
\* the process owns, in one statement), then setOwned. What a scheduler believes can be out of date
\* from the next step on: the partition row decides, and the fence checks it.
Tick(s) ==
    LET live2 == [live EXCEPT ![s] = TRUE]
        claim == owner # s /\ (owner = None \/ ~live2[owner]) /\ ~Locked
        owner2 == IF claim THEN s ELSE owner
    IN /\ live' = live2
       /\ owner' = owner2
       /\ believes' = [believes EXCEPT ![s] = (owner2 = s)]
       /\ UNCHANGED writing

\* No successful claim for the TTL (3 x OwnershipInterval = 6 s): a stall, a GC pause, the database
\* unreachable. The scheduler goes on believing it owns P until a tick lists what it owns.
LeaseExpires(s) ==
    /\ live[s]
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<owner, believes, writing>>

\* v2_delete_expired_processes locks P with NOWAIT only if the expired process owns it.
\* ON DELETE SET NULL clears the owner without changing what either scheduler believes.
Sweep(s) ==
    /\ owner = s /\ ~live[s] /\ ~Locked
    /\ owner' = None
    /\ UNCHANGED <<live, believes, writing>>

\* A batch acting for P runs v2_assert_partition_owner first. When another process owns P the
\* batch raises V2P01 and rolls back, which changes no state, so only the passing case is a step.
BeginWrite(s) ==
    /\ believes[s] /\ ~writing[s] /\ owner = s
    /\ writing' = [writing EXCEPT ![s] = TRUE]
    /\ UNCHANGED <<owner, live, believes>>

CommitWrite(s) ==
    /\ writing[s]
    /\ writing' = [writing EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<owner, live, believes>>

\* Start's stop function: cancel and wait for the loops, setOwned(nil), ReleasePartitions, DeleteProcess.
ShutDown(s) ==
    /\ live[s] /\ ~writing[s]
    /\ believes' = [believes EXCEPT ![s] = FALSE]
    /\ owner' = IF owner = s THEN None ELSE owner
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ UNCHANGED writing

Next == \E s \in Procs :
    Tick(s) \/ LeaseExpires(s) \/ Sweep(s) \/ BeginWrite(s) \/ CommitWrite(s) \/ ShutDown(s)

\* A batch that passed the fence commits only while its process still owns P.
FenceHolds == \A s \in Procs : writing[s] => owner = s
====
