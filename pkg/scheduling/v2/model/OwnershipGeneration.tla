---- MODULE OwnershipGeneration ----
\* One partition, two schedulers. A pass writes a fenced batch followed by separate cancels.
\* Scheduler at a2a22bef8, ownership SQL at 535ff2cdf.
EXTENDS Naturals
CONSTANTS A, B, None
Procs == {A, B}

VARIABLES owner, gen, live,    \* v2_partition and v2_process
          listed,              \* grant returned by the claim, pending setOwned
          mgrGen,              \* manager's generation, or 0 if stopped
          pass,                \* stage of each manager's pass
          foreignWrite         \* a write committed under another owner

Init ==
    /\ owner = None /\ gen = 0
    /\ live = [s \in Procs |-> FALSE]
    /\ listed = [s \in Procs |-> None]
    /\ mgrGen = [s \in Procs |-> 0]
    /\ pass = [s \in Procs |-> "idle"]
    /\ foreignWrite = FALSE

\* v2_claim_partitions renews the lease, skips locked rows and returns the grants.
\* A result of 0 means the partition was absent from the returned list.
Claim(s) ==
    LET locked == \E t \in Procs : pass[t] = "writing"
        take == owner # s /\ (owner = None \/ ~live[owner]) /\ ~locked
    IN /\ listed[s] = None
       /\ live' = [live EXCEPT ![s] = TRUE]
       /\ owner' = IF take THEN s ELSE owner
       /\ gen' = IF take THEN gen + 1 ELSE gen
       /\ listed' = [listed EXCEPT ![s] = IF owner' = s THEN gen' ELSE 0]
       /\ UNCHANGED <<mgrGen, pass, foreignWrite>>

\* pool.go: setOwned stops managers whose grant changed. A new manager starts fresh.
SetOwned(s) ==
    /\ listed[s] # None
    /\ mgrGen' = [mgrGen EXCEPT ![s] = listed[s]]
    /\ pass' = [pass EXCEPT ![s] = IF mgrGen[s] = listed[s] THEN @ ELSE "idle"]
    /\ listed' = [listed EXCEPT ![s] = None]
    /\ UNCHANGED <<owner, gen, live, foreignWrite>>

\* namespaceManager.pass can decide well before WriteDecisions sends the batch.
BuildPass(s) ==
    /\ mgrGen[s] # 0 /\ pass[s] = "idle"
    /\ pass' = [pass EXCEPT ![s] = "ready"]
    /\ UNCHANGED <<owner, gen, live, listed, mgrGen, foreignWrite>>

\* queueFence checks the process and generation. A successful batch holds the row
\* FOR SHARE until commit. V2P01 rolls back the batch and skips the cancels.
BeginWrite(s) ==
    /\ pass[s] = "ready"
    /\ pass' = [pass EXCEPT ![s] = IF owner = s /\ mgrGen[s] = gen THEN "writing" ELSE "idle"]
    /\ UNCHANGED <<owner, gen, live, listed, mgrGen, foreignWrite>>

CommitWrite(s) ==
    /\ pass[s] = "writing"
    /\ \E next \in {"idle", "cancels"} : pass' = [pass EXCEPT ![s] = next]
    /\ foreignWrite' = (foreignWrite \/ owner # s)
    /\ UNCHANGED <<owner, gen, live, listed, mgrGen>>

\* pass.go: cancel finalizes a task in its own transaction. The attempt still matches.
RunCancels(s) ==
    /\ pass[s] = "cancels"
    /\ pass' = [pass EXCEPT ![s] = "idle"]
    /\ foreignWrite' = (foreignWrite \/ owner # s)
    /\ UNCHANGED <<owner, gen, live, listed, mgrGen>>

\* A missed renewal does not stop a manager. It runs until setOwned drops its grant.
LeaseExpires(s) ==
    /\ live[s]
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<owner, gen, listed, mgrGen, pass, foreignWrite>>

ShutDown(s) ==
    /\ live[s] /\ pass[s] # "writing" /\ listed[s] = None
    /\ mgrGen' = [mgrGen EXCEPT ![s] = 0]
    /\ pass' = [pass EXCEPT ![s] = "idle"]
    /\ owner' = IF owner = s THEN None ELSE owner
    /\ live' = [live EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<gen, listed, foreignWrite>>

Next == \E s \in Procs :
    \/ Claim(s) \/ SetOwned(s) \/ BuildPass(s) \/ BeginWrite(s)
    \/ CommitWrite(s) \/ RunCancels(s) \/ LeaseExpires(s) \/ ShutDown(s)

Bound == gen <= 4
OwnerOnlyWrites == ~foreignWrite
====
