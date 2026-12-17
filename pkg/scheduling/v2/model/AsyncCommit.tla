---- MODULE AsyncCommit ----
\* One task, two workers, and a database that can lose its last unflushed commits. The scheduler
\* commits a pass that only assigns with synchronous_commit = off and then pushes the assignment to
\* the worker, so a worker can hold an assignment the database no longer has.
\* File:line references are to commit a2a22bef8. See README.md for how to run it and what it leaves out.
\* Database side: the task's v2_active_runs row (db), and the same row as of the last WAL flush
\* (flushed), which is what a crash leaves.
\* Go side: the owning scheduler's in-memory task (mem, pkg/scheduling/v2/state.go:53).
\* Worker side: every assignment message a worker received (execs). The worker runs each one.
EXTENDS Naturals, FiniteSets, TLC
CONSTANTS W1, W2, None,
          MaxAttempt,   \* bound on the attempt number
          MaxExecs,     \* bound on the assignment messages sent
          Bump,         \* a task loaded QUEUED skips an attempt number (scheduler.go:209-210)
          MustReload,   \* a database loss always rebuilds the scheduler's memory before it acts again
          StatusGuard,  \* a worker's report is refused unless the row is ASSIGNED or RUNNING (workerStatuses, ingest.go)
          SyncBump      \* proposed: an assignment that bumps the attempt waits for its WAL flush
Workers == {W1, W2}
VARIABLES db, flushed, mem, stale, lost, execs, accepted, ghost
vars == <<db, flushed, mem, stale, lost, execs, accepted, ghost>>

Row(status, attempt, worker) == [status |-> status, attempt |-> attempt, worker |-> worker]
Mem(state, attempt, bump, worker) == [state |-> state, attempt |-> attempt, bump |-> bump, worker |-> worker]

\* The task was created while the scheduler was live (apply.go:137-176): QUEUED on attempt 0, no bump.
\* TASK_CREATED commits synchronously.
Init ==
    /\ db = Row("QUEUED", 0, None)
    /\ flushed = db
    /\ mem = Mem("queued", 0, FALSE, None)
    /\ stale = FALSE
    /\ lost = {}
    /\ execs = {}
    /\ accepted = {}
    /\ ghost = FALSE

\* One pass that assigns the task to w (decide.go:196-225, pass.go:155-192, 391-446, 675-708).
\* AssignTaskGuarded (tasks.sql:69-131) writes only while the row is QUEUED on the attempt the
\* decision was made for; it adds the bump to the row's attempt, and the message carries the sum.
\* The batch commits without waiting for its flush (pass.go:179-183), the message is pushed
\* (pass.go:704-706) and the returned TASK_ASSIGNED is applied to memory (namespace_manager.go:247-249,
\* apply.go:208-227). Those three run in one goroutine; the only thing that can come between them is
\* the database losing the commit, and Lose right after this step reaches the same states.
\* A decision whose guard does not hold writes nothing, so it is not a step.
Assign(w) ==
    LET b == IF mem.bump THEN 1 ELSE 0
        a == mem.attempt + b
        row == Row("ASSIGNED", a, w)
    IN /\ ~stale
       /\ mem.state = "queued"
       /\ db.status = "QUEUED" /\ db.attempt = mem.attempt
       /\ a <= MaxAttempt /\ Cardinality(execs) < MaxExecs
       /\ db' = row
       /\ flushed' = IF SyncBump /\ mem.bump THEN row ELSE flushed
       /\ execs' = execs \cup {[w |-> w, attempt |-> a, n |-> Cardinality(execs) + 1]}
       /\ mem' = Mem("assigned", a, FALSE, w)
       /\ UNCHANGED <<stale, lost, accepted, ghost>>

\* The acknowledgement window passes with no report (decide.go:115-129): RequeueTaskGuarded
\* (tasks.sql:133-177) writes only while the row is ASSIGNED on that attempt, and moves the attempt
\* on by one. A pass that requeues waits for its flush (pass.go:124-126). Applied to memory by
\* apply.go:234-254.
Requeue ==
    LET row == Row("QUEUED", db.attempt + 1, None)
    IN /\ ~stale
       /\ mem.state = "assigned"
       /\ db.status = "ASSIGNED" /\ db.attempt = mem.attempt
       /\ db.attempt < MaxAttempt
       /\ db' = row
       /\ flushed' = row
       /\ mem' = Mem("queued", row.attempt, mem.bump, None)
       /\ UNCHANGED <<stale, lost, execs, accepted, ghost>>

\* The WAL writer flushes what asynchronous commits left behind.
WalFlush ==
    /\ db # flushed
    /\ flushed' = db
    /\ UNCHANGED <<db, mem, stale, lost, execs, accepted, ghost>>

\* Postgres crashes and recovers to its last flush. Only an assignment can be unflushed, and it is
\* the one of the last message sent.
Lose ==
    /\ db # flushed
    /\ db' = flushed
    /\ lost' = lost \cup {Cardinality(execs)}
    /\ stale' = MustReload
    /\ UNCHANGED <<flushed, mem, execs, accepted, ghost>>

\* partition_manager.go:136-151: tail() stops every loop and loads a fresh snapshot. It runs when
\* a poll or a snapshot fails, when the process restarts and when another process takes the
\* partition over. scheduler.go:179-233: a task loaded QUEUED gets bump; one loaded ASSIGNED or
\* RUNNING keeps its worker; a final task is not in the snapshot.
Reload ==
    /\ mem' = CASE db.status = "QUEUED" -> Mem("queued", db.attempt, Bump, None)
                [] db.status \in {"ASSIGNED", "RUNNING"} -> Mem("assigned", db.attempt, FALSE, db.worker)
                [] OTHER -> Mem("none", 0, FALSE, None)
    /\ stale' = FALSE
    /\ UNCHANGED <<db, flushed, lost, execs, accepted, ghost>>

Assigned(e) == db.status \in {"ASSIGNED", "RUNNING"} /\ db.worker = e.w /\ db.attempt = e.attempt

\* The worker that received e reports on it: StartTask or a final report (FinalizeTask with
\* FromWorker, ingest.go). Both run v2_lock_task (v2.sql) with the attempt and, under StatusGuard,
\* the statuses ASSIGNED and RUNNING, so the report is accepted when the task is assigned and on
\* that attempt, whoever its worker. A refused report changes nothing, so it is not a step. A report
\* commits synchronously, which flushes everything before it.
Report(e, to) ==
    LET row == [db EXCEPT !.status = to]
    IN /\ db.status # "DONE"
       /\ db.attempt = e.attempt
       /\ StatusGuard => db.status \in {"ASSIGNED", "RUNNING"}
       /\ db' = row
       /\ flushed' = row
       /\ accepted' = accepted \cup {e}
       /\ ghost' = (ghost \/ ~Assigned(e))
       /\ UNCHANGED <<mem, stale, lost, execs>>

Next ==
    \/ \E w \in Workers : Assign(w)
    \/ Requeue
    \/ WalFlush
    \/ Lose
    \/ Reload
    \/ \E e \in execs, to \in {"RUNNING", "DONE"} : Report(e, to)

Spec == Init /\ [][Next]_vars

\* A report is accepted only when the database's current assignment is that worker and that attempt.
NoGhostAccept == ~ghost
\* Two different assignment messages are never both accepted for the task.
NoDoubleAccept == Cardinality(accepted) <= 1
\* The scheduler never acts on a memory that says ASSIGNED while the database says QUEUED: no
\* decision it can write from there passes its guard.
NoOrphan == ~(~stale /\ mem.state = "assigned" /\ db.status = "QUEUED")

\* Not a rule of the design: a worker that received an assignment the database then lost runs the
\* task body, and so does the worker of the next assignment. Checked to show TLC reaching it.
RunsOnceDespiteLoss == ~(\E e, f \in execs : e.n \in lost /\ f.n > e.n)
====
