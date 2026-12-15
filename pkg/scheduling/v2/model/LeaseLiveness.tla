---- MODULE LeaseLiveness ----
\* Does every partition end up with a live owner that is doing its work? NP partitions (a stand-in
\* for 64) and a few scheduler processes, each ticking through pool.go reconcile one statement at
\* a time. File:line references are to sql/schema/v2.sql and pkg/scheduling/v2/pool.go on the
\* ownership branch (PR #5777); partition managers are the scheduler branch (commit 0c0e6a67f).
\* See README.md for how to run it and what it leaves out.
\* Database side: v2_process.expires_at (live), v2_partition.owner_process_id (owner).
\* Go side: the process runs (up), where its tick is (pc), what the claim listed (seen), and
\* SchedulingPool.owned, the partitions it runs a manager for (mem).
EXTENDS Integers, FiniteSets, TLC
CONSTANTS Procs, None,
          NP,             \* number of partitions
          InitUp,         \* the processes running at the start
          MaxChurn,       \* how many times a process may start, crash or shut down
          NoClaim,        \* mode (b): these heartbeat, but their claim always fails
          Stuck,          \* mode (c): these heartbeat and claim, but their partition loops never poll
          LeaseInClaim,   \* the claim renews the lease; there is no separate heartbeat (the code)
          ProgressLease,  \* proposed: the lease is renewed only while every partition in `owned` polled within the TTL
          StuckRejoins,   \* with ProgressLease: a process whose lease lapsed drops `owned` and ticks on
          SlowRebalance   \* assumption: a tick that starts or stops managers can outlast the TTL
Parts == 1..NP
VARIABLES up, live, owner, pc, seen, mem, churn
vars == <<up, live, owner, pc, seen, mem, churn>>

FirstPc == IF LeaseInClaim THEN "claim" ELSE "hb"

Init ==
    /\ up = [s \in Procs |-> s \in InitUp]
    /\ live = [s \in Procs |-> FALSE]
    /\ owner = [p \in Parts |-> None]
    /\ pc = [s \in Procs |-> FirstPc]
    /\ seen = [s \in Procs |-> {}]
    /\ mem = [s \in Procs |-> {}]
    /\ churn = 0

Owned(s) == {p \in Parts : owner[p] = s}
\* ceil(partitions / live SCHEDULER rows): v2.sql:658-661 and FairShare (ownership.go:120-133).
Share(l) ==
    LET n == Cardinality({s \in Procs : l[s]})
        m == IF n = 0 THEN 1 ELSE n
    IN (NP + m - 1) \div m
\* The k lowest ids of S: ORDER BY p.id LIMIT k (v2.sql:670-671), owned[:fair] (pool.go:224).
Lowest(S, k) == {p \in S : Cardinality({q \in S : q < p}) < k}
\* With ProgressLease a process renews only while every partition it runs a manager for polls.
Renews(s) == ~(ProgressLease /\ s \in Stuck /\ mem[s] # {})

\* Without LeaseInClaim: a separate v2_heartbeat_process ahead of the claim creates or renews the
\* process row. The code has no such step.
Heartbeat(s) ==
    /\ up[s] /\ pc[s] = "hb" /\ Renews(s)
    /\ live' = [live EXCEPT ![s] = TRUE]
    /\ pc' = [pc EXCEPT ![s] = "claim"]
    /\ UNCHANGED <<up, owner, seen, mem, churn>>

\* pool.go reconcile: v2_claim_partitions takes up to share - owned of the partitions with no owner
\* or an expired owner, lowest ids first, and returns what the process owns afterwards. Left out:
\* SKIP LOCKED on the partitions, and the claim's snapshot: it can predate a renewal the owner
\* commits meanwhile, and then the claim takes a partition from an owner that just renewed. This one
\* step reads the lease as it is.
\* With LeaseInClaim the same statement renews the lease first, so a claim that fails renews nothing
\* and is not a step.
Claim(s) ==
    /\ up[s] /\ pc[s] = "claim" /\ s \notin NoClaim
    /\ LeaseInClaim => Renews(s)
    /\ LET live2 == IF LeaseInClaim THEN [live EXCEPT ![s] = TRUE] ELSE live
           want == Share(live2) - Cardinality(Owned(s))
           claimable == {p \in Parts : owner[p] = None \/ ~live2[owner[p]]}
           take == IF want > 0 THEN Lowest(claimable, want) ELSE {}
           owner2 == [p \in Parts |-> IF p \in take THEN s ELSE owner[p]]
       IN /\ live' = live2
          /\ owner' = owner2
          /\ seen' = [seen EXCEPT ![s] = {p \in Parts : owner2[p] = s}]
    /\ pc' = [pc EXCEPT ![s] = "release"]
    /\ UNCHANGED <<up, mem, churn>>

\* Without LeaseInClaim: the claim failed after the heartbeat renewed, reconcile returns. `owned`
\* stays as it was.
ClaimFails(s) ==
    /\ up[s] /\ pc[s] = "claim" /\ s \in NoClaim /\ ~LeaseInClaim
    /\ pc' = [pc EXCEPT ![s] = "hb"]
    /\ UNCHANGED <<up, live, owner, seen, mem, churn>>

\* pool.go:185, 217-245: FairShare counts the live rows again; above the share, the process keeps
\* owned[:fair] and releases the rest (v2_release_partitions, v2.sql:753-767), then setOwned. On
\* the scheduler branch setOwned stops the managers of what it gave up and startPartitions starts
\* one for each partition it kept (pool.go:225-229 at 0c0e6a67f).
ReleaseExcess(s) ==
    /\ up[s] /\ pc[s] = "release"
    /\ LET keep == Lowest(seen[s], Share(live))
       IN /\ owner' = [p \in Parts |-> IF p \in seen[s] \ keep /\ owner[p] = s THEN None ELSE owner[p]]
          /\ mem' = [mem EXCEPT ![s] = keep]
    /\ seen' = [seen EXCEPT ![s] = {}]
    /\ pc' = [pc EXCEPT ![s] = FirstPc]
    /\ UNCHANGED <<up, live, churn>>

Tick(s) == Heartbeat(s) \/ Claim(s) \/ ClaimFails(s) \/ ReleaseExcess(s)

\* The tick has managers to start or stop before it can heartbeat again.
HasWork(s) == seen[s] # mem[s] \/ Cardinality(seen[s]) > Share(live)

\* The TTL (3 x OwnershipInterval = 6 s) passes with no renewal: the process is gone, or it does
\* not renew (ProgressLease), or its tick is still busy (SlowRebalance). With StuckRejoins (proposed,
\* with ProgressLease) the process drops `owned` when its own lease lapses.
Expire(s) ==
    /\ live[s]
    /\ \/ ~up[s]
       \/ up[s] /\ ~Renews(s)
       \/ up[s] /\ SlowRebalance /\ pc[s] = "release" /\ HasWork(s)
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ mem' = IF up[s] /\ ~Renews(s) /\ StuckRejoins THEN [mem EXCEPT ![s] = {}] ELSE mem
    /\ UNCHANGED <<up, owner, pc, seen, churn>>

Healthy(s) == s \notin NoClaim \cup Stuck
\* A process may go away only while another healthy one keeps running.
CanLeave(s) == up[s] /\ churn < MaxChurn /\ \E t \in Procs \ {s} : up[t] /\ Healthy(t)
Gone(s) ==
    /\ up' = [up EXCEPT ![s] = FALSE]
    /\ pc' = [pc EXCEPT ![s] = FirstPc]
    /\ seen' = [seen EXCEPT ![s] = {}]
    /\ mem' = [mem EXCEPT ![s] = {}]
    /\ churn' = churn + 1

\* The process dies. Its row stays until the TTL passes.
Crash(s) ==
    /\ CanLeave(s)
    /\ Gone(s)
    /\ UNCHANGED <<live, owner>>

\* Start's stop function (pool.go:120-139): ReleasePartitions, DeleteProcess.
ShutDown(s) ==
    /\ CanLeave(s)
    /\ Gone(s)
    /\ owner' = [p \in Parts |-> IF owner[p] = s THEN None ELSE owner[p]]
    /\ live' = [live EXCEPT ![s] = FALSE]

\* A new process starts under a new id (pool.go:63), so nothing is left of the name it reuses here.
Start(s) ==
    /\ ~up[s] /\ ~live[s] /\ Owned(s) = {} /\ churn < MaxChurn
    /\ up' = [up EXCEPT ![s] = TRUE]
    /\ churn' = churn + 1
    /\ UNCHANGED <<live, owner, pc, seen, mem>>

Next == \E s \in Procs :
    Heartbeat(s) \/ Claim(s) \/ ClaimFails(s) \/ ReleaseExcess(s) \/ Expire(s)
        \/ Crash(s) \/ ShutDown(s) \/ Start(s)

\* Every running process keeps ticking, and a lease that is not renewed runs out.
Fairness == \A s \in Procs : WF_vars(Tick(s)) /\ WF_vars(Expire(s))
Spec == Init /\ [][Next]_vars /\ Fairness

\* p is owned by a live process that runs a manager for it, and the manager polls.
Served(p) == \E s \in Procs : owner[p] = s /\ up[s] /\ live[s] /\ p \in mem[s] /\ s \notin Stuck
\* From some point on, every partition is served.
EventuallyServed == <>[](\A p \in Parts : Served(p))
\* No partition has a manager in two live processes.
OneManager == \A p \in Parts : Cardinality({s \in Procs : up[s] /\ live[s] /\ p \in mem[s]}) <= 1
====
