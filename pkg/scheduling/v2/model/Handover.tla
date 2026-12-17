---- MODULE Handover ----
\* One namespace's log on one v2 partition while the partition changes owner: chunks, writers that
\* follow a cached active chunk, a graceful release, and the new owner's snapshot and reader.
\* References are to 535ff2cdf for the schema and PartitionCache, a2a22bef8 for the scheduler.
\* Writers take their xid before their event id, as in TailReader.tla.
EXTENDS Naturals, Sequences
CONSTANTS Writers, MaxChunk, MaxPolls,
          W   \* catchUpWindow (partition_manager.go:22), 131072 in the code
VARIABLES nextId, nextXid, cstate,
          wpc, wchunk, wxid, wid,
          hstep, snap, hz,
          rpc, rxmin, applied, readPos, pending, horizon, delivered, rchunks, rfrom, polls
dbvars == <<nextId, nextXid, cstate>>
wvars == <<wpc, wchunk, wxid, wid>>
hvars == <<hstep, snap, hz>>
rvars == <<rpc, rxmin, applied, readPos, pending, horizon, delivered, rchunks, rfrom, polls>>

Chunks == 1..MaxChunk
Min(S) == CHOOSE x \in S : \A y \in S : x <= y
Max(S) == CHOOSE x \in S : \A y \in S : x >= y

Init ==
    /\ nextId = 1 /\ nextXid = 1
    /\ cstate = [c \in Chunks |-> IF c = 1 THEN "OPEN" ELSE "PENDING"]
    /\ wpc = [w \in Writers |-> "idle"]
    /\ wchunk = [w \in Writers |-> 0] /\ wxid = [w \in Writers |-> 0] /\ wid = [w \in Writers |-> 0]
    /\ hstep = "owned" /\ snap = {} /\ hz = 0
    /\ rpc = "idle" /\ rxmin = 0 /\ applied = 0 /\ readPos = 0 /\ pending = <<>> /\ horizon = 0
    /\ delivered = {} /\ rchunks = {} /\ rfrom = {} /\ polls = 0

Committed == {w \in Writers : wpc[w] = "committed"}
Running == {w \in Writers : wpc[w] \in {"begun", "inserted"}}
SnapshotXmin == IF Running = {} THEN nextXid ELSE Min({wxid[w] : w \in Running})
\* ListTailChunks (sqlcv2/tail.sql:47): the partition's OPEN and CLOSING chunks.
TailChunks == {c \in Chunks : cstate[c] \in {"OPEN", "CLOSING"}}

\* ---- writers ----

\* PartitionCache.Resolve (partition.go:155-179): the active chunk as the process last read it
\* (Refresh, partition.go:86). The writer may use it any time later: a stale cache.
Resolve(w) ==
    /\ wpc[w] = "idle"
    /\ wpc' = [wpc EXCEPT ![w] = "resolved"]
    /\ wchunk' = [wchunk EXCEPT ![w] = CHOOSE c \in Chunks : cstate[c] = "OPEN"]
    /\ UNCHANGED <<dbvars, wxid, wid, hvars, rvars>>

\* The transaction's xid, ahead of its first event (Pipeline.takeTransactionID, pipeline.go).
Begin(w) ==
    /\ wpc[w] = "resolved"
    /\ wpc' = [wpc EXCEPT ![w] = "begun"]
    /\ wxid' = [wxid EXCEPT ![w] = nextXid]
    /\ nextXid' = nextXid + 1
    /\ UNCHANGED <<nextId, cstate, wchunk, wid, hvars, rvars>>

\* A stale PartitionCache can still direct an insert to a sealed table. The trigger
\* installed by v2_seal_chunks refuses it with V2C01.
Insert(w) ==
    /\ wpc[w] = "begun"
    /\ cstate[wchunk[w]] # "SEALED"
    /\ wpc' = [wpc EXCEPT ![w] = "inserted"]
    /\ wid' = [wid EXCEPT ![w] = nextId]
    /\ nextId' = nextId + 1
    /\ UNCHANGED <<nextXid, cstate, wchunk, wxid, hvars, rvars>>

InsertRefused(w) ==
    /\ wpc[w] = "begun"
    /\ cstate[wchunk[w]] = "SEALED"
    /\ wpc' = [wpc EXCEPT ![w] = "aborted"]
    /\ UNCHANGED <<dbvars, wchunk, wxid, wid, hvars, rvars>>

Commit(w) ==
    /\ wpc[w] = "inserted"
    /\ wpc' = [wpc EXCEPT ![w] = "committed"]
    /\ UNCHANGED <<dbvars, wchunk, wxid, wid, hvars, rvars>>

Rollback(w) ==
    /\ wpc[w] = "inserted"
    /\ wpc' = [wpc EXCEPT ![w] = "aborted"]
    /\ UNCHANGED <<dbvars, wchunk, wxid, wid, hvars, rvars>>

\* ---- chunks ----

\* v2_activate_next_chunk (v2.sql:233-271): the next chunk becomes OPEN with first_event_id taken
\* from the partition sequence, the previous one CLOSING.
Roll ==
    \E c \in Chunks :
        /\ cstate[c] = "OPEN" /\ c < MaxChunk
        /\ cstate' = [cstate EXCEPT ![c] = "CLOSING", ![c + 1] = "OPEN"]
        /\ nextId' = nextId + 1
        /\ UNCHANGED <<nextXid, wvars, hvars, rvars>>

\* CREATE TRIGGER takes a table lock that waits for transactions with inserts in flight.
\* Model one chunk of the partition's batch at a time (v2_seal_chunks, v2.sql:286-318).
SealChunk(c) ==
    /\ cstate[c] = "CLOSING"
    /\ \A w \in Writers : wchunk[w] = c => wpc[w] # "inserted"
    /\ cstate' = [cstate EXCEPT ![c] = "SEALED"]
    /\ UNCHANGED <<nextId, nextXid, wvars, hvars, rvars>>

\* partitionManager.stop deletes the old owner's PRIMARY row before releasing the
\* partition (partition_manager.go:82-93). No checkpoint survives into LoadSnapshot.
ReleasePartition ==
    /\ hstep = "owned"
    /\ hstep' = "snapshot"
    /\ UNCHANGED <<dbvars, wvars, snap, hz, rvars>>

\* LoadSnapshot's REPEATABLE READ views include the effects of all events committed
\* at the snapshot (scheduler.go:66). Each writer projects in the batch that appends.
LoadSnapshot ==
    /\ hstep = "snapshot"
    /\ snap' = Committed
    /\ hstep' = "horizon"
    /\ UNCHANGED <<dbvars, wvars, hz, rvars>>

\* The partition sequence's last_value is read after the snapshot (scheduler.go:77).
ReadHorizon ==
    /\ hstep = "horizon"
    /\ hz' = nextId - 1
    /\ hstep' = "list"
    /\ UNCHANGED <<dbvars, wvars, snap, rvars>>

\* PollNamespaces with no cursors (partition_manager.go:159).
ListChunks ==
    /\ hstep = "list"
    /\ rchunks' = TailChunks
    /\ hstep' = "start"
    /\ UNCHANGED <<dbvars, wvars, snap, hz, rpc, rxmin, applied, readPos, pending,
                   horizon, delivered, rfrom, polls>>

\* With no PRIMARY row, startLoops reads only the last W ids (partition_manager.go:404-410).
StartReader ==
    /\ hstep = "start"
    /\ applied' = IF hz > W THEN hz - W ELSE 0
    /\ readPos' = applied'
    /\ horizon' = hz
    /\ hstep' = "poll"
    /\ UNCHANGED <<dbvars, wvars, snap, hz, rpc, rxmin, pending, delivered, rchunks, rfrom, polls>>

\* ---- the new owner's polls (reader.poll, reader.go:192-271; PollNamespaces, scheduler.go:222) ----

RowsIn(lo, hi) == {w \in Committed : wchunk[w] \in rchunks /\ lo < wid[w] /\ wid[w] <= hi}

\* Statement [1], pg_current_snapshot() (scheduler.go:224).
PollSnapshot ==
    /\ hstep = "poll" /\ rpc = "idle" /\ polls < MaxPolls
    /\ rxmin' = SnapshotXmin
    /\ polls' = polls + 1
    /\ rpc' = "reread"
    /\ UNCHANGED <<dbvars, wvars, hvars, applied, readPos, pending, horizon, delivered, rchunks, rfrom>>

\* Statements [2], the re-read of (applied, readPos] on every chunk of the list (scheduler.go:235-241).
PollReread ==
    /\ rpc = "reread"
    /\ LET rows == RowsIn(applied, readPos)
       IN /\ delivered' = delivered \cup {wid[w] : w \in rows}
          /\ rfrom' = {wchunk[w] : w \in rows}
    /\ rpc' = "new"
    /\ UNCHANGED <<dbvars, wvars, hvars, rxmin, applied, readPos, pending, horizon, rchunks, polls>>

\* Statements [3], the rows above readPos on every chunk of the list (scheduler.go:243).
PollNew ==
    /\ rpc = "new"
    /\ LET rows == RowsIn(readPos, nextId)
       IN /\ delivered' = delivered \cup {wid[w] : w \in rows}
          /\ rfrom' = rfrom \cup {wchunk[w] : w \in rows}
          /\ readPos' = Max({wid[w] : w \in rows} \cup {readPos})
    /\ rpc' = "bound"
    /\ UNCHANGED <<dbvars, wvars, hvars, rxmin, applied, pending, horizon, rchunks, polls>>

\* nsState.advance (reader.go:49-77).
RECURSIVE Advance(_, _, _)
Advance(pend, app, x) ==
    IF pend = <<>> THEN [pending |-> pend, applied |-> app]
    ELSE IF Head(pend).m <= app THEN Advance(Tail(pend), app, x)
    ELSE IF x < Head(pend).bound THEN [pending |-> pend, applied |-> app]
    ELSE Advance(Tail(pend), Head(pend).m, x)

\* Statement [4], pg_current_xact_id() (scheduler.go:248), and the chunk list for the next poll,
\* ListTailChunks (scheduler.go:249). Then in Go: the horizon rule (reader.go:250-252), advance
\* (reader.go:254), the pending read (reader.go:259-261) and retain (reader.go:276-312): a chunk
\* that left the list stays while this poll returned rows from it or the window is not empty.
PollBound ==
    /\ rpc = "bound"
    /\ LET rp == IF horizon > 0 /\ rchunks # {} /\ readPos < horizon THEN horizon ELSE readPos
           adv == Advance(pending, applied, rxmin)
           ahead == /\ rp > adv.applied
                    /\ adv.pending = <<>> \/ rp > adv.pending[Len(adv.pending)].m
           kept == {c \in rchunks : c \in rfrom \/ adv.applied < rp}
       IN /\ readPos' = rp
          /\ applied' = adv.applied
          /\ horizon' = IF horizon > 0 /\ adv.applied >= horizon THEN 0 ELSE horizon
          /\ pending' = IF ahead THEN Append(adv.pending, [m |-> rp, bound |-> nextXid])
                        ELSE adv.pending
          /\ rchunks' = TailChunks \cup kept
    /\ nextXid' = nextXid + 1
    /\ rpc' = "idle"
    /\ UNCHANGED <<nextId, cstate, wvars, hvars, rxmin, delivered, rfrom, polls>>

Next ==
    \/ \E w \in Writers : Resolve(w) \/ Begin(w) \/ Insert(w) \/ InsertRefused(w) \/ Commit(w) \/ Rollback(w)
    \/ Roll
    \/ \E c \in Chunks : SealChunk(c)
    \/ ReleasePartition \/ LoadSnapshot \/ ReadHorizon \/ ListChunks \/ StartReader
    \/ PollSnapshot \/ PollReread \/ PollNew \/ PollBound

\* Commit is enabled for every inserted row. A sealed chunk must have none left to commit.
SealHolds == \A w \in Writers : wpc[w] = "inserted" => cstate[wchunk[w]] # "SEALED"

\* Once the new owner's reader exists, every committed event at or below its applied position is in
\* the owner's snapshot or was delivered by the reader.
NoLostEvent ==
    hstep = "poll" => \A w \in Committed : wid[w] <= applied => w \in snap \/ wid[w] \in delivered
====
