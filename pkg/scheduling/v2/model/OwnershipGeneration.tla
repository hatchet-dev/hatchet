---- MODULE OwnershipGeneration ----
\* What a scheduler writes for partition P after it has lost P and claimed it back, and what a
\* claim generation changes. PartitionOwnership.tla shows the fence stops a batch from committing
\* under another owner; this model adds the scheduler's memory, which the fence does not see.
\* See README.md for how to run it and what it leaves out.
\*
\* Code read at 0c0e6a67f (scheduler) and 35cb3c9fc (schema, pool):
\*   pkg/scheduling/v2/pool.go            reconcile, setOwned
\*   pkg/scheduling/v2/namespace_manager.go pass
\*   pkg/repository/v2/pass.go            WriteDecisions, cancel
\*   sql/schema/v2.sql                    v2_claim_partitions, v2_assert_partition_owner
EXTENDS Naturals, TLC
CONSTANTS A, B, None,
    Generation,   \* TRUE: the claim bumps a generation; the fence and setOwned compare it
    FenceCancels, \* TRUE: a cancel's transaction starts with the fence
    SelfFence     \* TRUE: a scheduler drops P before the database expires its lease
Procs == {A, B}
NoPass == 99
NoTick == [owns |-> FALSE, gen |-> 99]

VARIABLES
    owner,      \* v2_partition.owner_process_id
    gen,        \* the proposed v2_partition generation: how many times P was claimed
    live,       \* v2_process.expires_at > now()
    listed,     \* reconcile has claimed and listed, and has not run setOwned yet
    believes,   \* P is in SchedulingPool.owned
    mgrGen,     \* 0: no partition manager; else the generation it was started under
    memv,       \* how many commits for P the manager's memory reflects
    pass,       \* a pass waiting to be written: the memv it was computed from
    cancels,    \* the pass's batch committed and its cancels have not run yet
    writing,    \* a batch passed the fence and holds P's row FOR SHARE
    dbv,        \* how many commits for P the database holds
    staleWrite, \* some batch passed the fence though computed from memory behind the database
    foreignWrite \* some write for P committed while its writer did not own P
vars == <<owner, gen, live, listed, believes, mgrGen, memv, pass, cancels, writing, dbv,
          staleWrite, foreignWrite>>

Init ==
    /\ owner = None /\ gen = 0 /\ dbv = 0
    /\ live = [s \in Procs |-> FALSE]
    /\ listed = [s \in Procs |-> NoTick]
    /\ believes = [s \in Procs |-> FALSE]
    /\ mgrGen = [s \in Procs |-> 0]
    /\ memv = [s \in Procs |-> 0]
    /\ pass = [s \in Procs |-> NoPass]
    /\ cancels = [s \in Procs |-> FALSE]
    /\ writing = [s \in Procs |-> FALSE]
    /\ staleWrite = FALSE /\ foreignWrite = FALSE

Locked == \E s \in Procs : writing[s]

\* v2_assert_partition_owner (v2.sql): with Generation the caller passes the generation of its grant
\* and the fence compares it. The pass on the scheduler branch passes none yet.
Fence(s) == owner = s /\ (Generation => mgrGen[s] = gen)

\* pool.go reconcile, database half: v2_claim_partitions renews the lease, claims (P has no owner
\* or its owner expired, and the row is not locked; the claim bumps v2_partition.generation) and
\* returns the grants, in one statement.
Claim(s) ==
    LET live2 == [live EXCEPT ![s] = TRUE]
        claim == owner # s /\ (owner = None \/ ~live2[owner]) /\ ~Locked
        owner2 == IF claim THEN s ELSE owner
        gen2 == IF claim THEN gen + 1 ELSE gen
    IN /\ listed[s] = NoTick
       /\ live' = live2 /\ owner' = owner2 /\ gen' = gen2
       /\ listed' = [listed EXCEPT ![s] = [owns |-> owner2 = s, gen |-> gen2]]
       /\ UNCHANGED <<believes, mgrGen, memv, pass, cancels, writing, dbv, staleWrite, foreignWrite>>

\* pool.go:315 setOwned, Go half. Today it restarts managers only when the set of owned ids
\* changed, so a scheduler that already believed it owned P keeps its manager and memory.
\* With Generation it also restarts when P's generation is not the one the manager started under.
\* A restart loads a snapshot (memory is current) and drops the pass in progress.
SetOwned(s) ==
    LET l == listed[s]
        restart == l.owns /\ (~believes[s] \/ (Generation /\ mgrGen[s] # l.gen))
        stop == ~l.owns
    IN /\ l # NoTick
       /\ listed' = [listed EXCEPT ![s] = NoTick]
       /\ believes' = [believes EXCEPT ![s] = l.owns]
       /\ mgrGen' = [mgrGen EXCEPT ![s] = IF stop THEN 0 ELSE IF restart THEN l.gen ELSE @]
       /\ memv' = [memv EXCEPT ![s] = IF restart THEN dbv ELSE @]
       /\ pass' = [pass EXCEPT ![s] = IF stop \/ restart THEN NoPass ELSE @]
       /\ cancels' = [cancels EXCEPT ![s] = IF stop \/ restart THEN FALSE ELSE @]
       /\ UNCHANGED <<owner, gen, live, writing, dbv, staleWrite, foreignWrite>>

\* The tail reader applies what others committed to P's log (partition_manager.go poll). Reads
\* are not fenced, so a scheduler that lost P can still catch up.
Poll(s) ==
    /\ mgrGen[s] # 0 /\ memv[s] # dbv
    /\ memv' = [memv EXCEPT ![s] = dbv]
    /\ UNCHANGED <<owner, gen, live, listed, believes, mgrGen, pass, cancels, writing, dbv,
                   staleWrite, foreignWrite>>

\* namespace_manager.go:214 pass: decide from memory. Worker slots, concurrency groups and rate
\* limits are counted in memory only; no statement in the batch re-checks them.
BuildPass(s) ==
    /\ mgrGen[s] # 0 /\ pass[s] = NoPass /\ ~cancels[s] /\ ~writing[s]
    /\ pass' = [pass EXCEPT ![s] = memv[s]]
    /\ UNCHANGED <<owner, gen, live, listed, believes, mgrGen, memv, cancels, writing, dbv,
                   staleWrite, foreignWrite>>

\* pass.go:124 queueFence is the batch's first statement. The pass may have been computed any
\* time earlier: a pause between deciding and sending is not visible to the database.
BeginWrite(s) ==
    /\ pass[s] # NoPass /\ ~writing[s] /\ Fence(s)
    /\ writing' = [writing EXCEPT ![s] = TRUE]
    /\ staleWrite' = (staleWrite \/ pass[s] # dbv)
    /\ UNCHANGED <<owner, gen, live, listed, believes, mgrGen, memv, pass, cancels, dbv, foreignWrite>>

\* The fence raises V2P01 and the batch rolls back.
Refused(s) ==
    /\ pass[s] # NoPass /\ ~writing[s] /\ ~Fence(s)
    /\ pass' = [pass EXCEPT ![s] = NoPass]
    /\ UNCHANGED <<owner, gen, live, listed, believes, mgrGen, memv, cancels, writing, dbv,
                   staleWrite, foreignWrite>>

\* pass.go:528 commit. The pass may carry cancels, which run after this commit (pass.go:159).
CommitWrite(s) ==
    /\ writing[s]
    /\ writing' = [writing EXCEPT ![s] = FALSE]
    /\ dbv' = dbv + 1
    /\ memv' = [memv EXCEPT ![s] = dbv + 1]
    /\ pass' = [pass EXCEPT ![s] = NoPass]
    /\ \E c \in BOOLEAN : cancels' = [cancels EXCEPT ![s] = c /\ mgrGen[s] # 0]
    /\ UNCHANGED <<owner, gen, live, listed, believes, mgrGen, staleWrite, foreignWrite>>

\* pass.go:159 cancel: each cancel is its own transaction, guarded by the task's attempt only
\* (v2_lock_task). With FenceCancels the transaction starts with the fence and is refused instead.
RunCancels(s) ==
    /\ cancels[s] /\ ~writing[s]
    /\ cancels' = [cancels EXCEPT ![s] = FALSE]
    /\ IF FenceCancels /\ ~Fence(s)
       THEN UNCHANGED <<dbv, memv, foreignWrite>>
       ELSE /\ dbv' = dbv + 1
            /\ memv' = [memv EXCEPT ![s] = dbv + 1]
            /\ foreignWrite' = (foreignWrite \/ owner # s)
    /\ UNCHANGED <<owner, gen, live, listed, believes, mgrGen, pass, writing, staleWrite>>

\* The local deadline (pool.go expire: last successful claim's send time + TTL - one interval): stop
\* P's loops. Atomic here; in the code stopping takes time, and a paused process runs no timer, so
\* SelfFence = FALSE stands for a process paused past its deadline.
DropLocally(s) ==
    /\ SelfFence /\ believes[s] /\ listed[s] = NoTick
    /\ believes' = [believes EXCEPT ![s] = FALSE]
    /\ mgrGen' = [mgrGen EXCEPT ![s] = 0]
    /\ pass' = [pass EXCEPT ![s] = NoPass]
    /\ cancels' = [cancels EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<owner, gen, live, listed, memv, writing, dbv, staleWrite, foreignWrite>>

\* No successful claim for the TTL. Without SelfFence nothing stops the scheduler's loops first: the
\* process was paused past its local deadline.
LeaseExpires(s) ==
    /\ live[s] /\ listed[s] = NoTick
    /\ SelfFence => ~believes[s]
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<owner, gen, listed, believes, mgrGen, memv, pass, cancels, writing, dbv,
                   staleWrite, foreignWrite>>

\* Start's stop function: stop the loops, setOwned(nil), ReleasePartitions, DeleteProcess.
ShutDown(s) ==
    /\ live[s] /\ ~writing[s] /\ listed[s] = NoTick
    /\ believes' = [believes EXCEPT ![s] = FALSE]
    /\ mgrGen' = [mgrGen EXCEPT ![s] = 0]
    /\ pass' = [pass EXCEPT ![s] = NoPass]
    /\ cancels' = [cancels EXCEPT ![s] = FALSE]
    /\ owner' = IF owner = s THEN None ELSE owner
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<gen, listed, memv, writing, dbv, staleWrite, foreignWrite>>

Next == \E s \in Procs :
    \/ Claim(s) \/ SetOwned(s) \/ Poll(s) \/ BuildPass(s) \/ BeginWrite(s) \/ Refused(s)
    \/ CommitWrite(s) \/ RunCancels(s) \/ DropLocally(s) \/ LeaseExpires(s) \/ ShutDown(s)

Spec == Init /\ [][Next]_vars

\* Keeps the state space finite: three commits and four claims are enough for every path below.
Bound == dbv <= 3 /\ gen <= 4

\* A batch that passed the fence commits only while its process still owns P.
FenceHolds == \A s \in Procs : writing[s] => owner = s
\* A batch that passes the fence was computed from memory that has every commit for P.
FreshDecisions == ~staleWrite
\* Every write a scheduler commits for P commits while that scheduler owns P.
OwnerOnlyWrites == ~foreignWrite
\* At most one scheduler believes it owns P. Not needed for the three rules above.
OneBeliever == ~(believes[A] /\ believes[B])
====
