---- MODULE ChunkSeal ----
\* One partition's event-log chunks and the writers that follow a cached active chunk
\* (PartitionCache in pkg/repository/v2/partition.go; v2_activate_next_chunk and v2_seal_chunks in
\* sql/schema/v2.sql).
EXTENDS Naturals
CONSTANTS Writers, MaxChunk
VARIABLES cstate,          \* v2_stream_chunk.state
          wpc, wchunk      \* a writer's step, and the chunk its cache named

Chunks == 1..MaxChunk

Init ==
    /\ cstate = [c \in Chunks |-> IF c = 1 THEN "OPEN" ELSE "PENDING"]
    /\ wpc = [w \in Writers |-> "idle"]
    /\ wchunk = [w \in Writers |-> 1]

\* PartitionCache.Resolve: the active chunk as last read. The writer may use it any time later.
Resolve(w) ==
    /\ wpc[w] \in {"idle", "done"}
    /\ wpc' = [wpc EXCEPT ![w] = "resolved"]
    /\ wchunk' = [wchunk EXCEPT ![w] = CHOOSE c \in Chunks : cstate[c] = "OPEN"]
    /\ UNCHANGED cstate

\* The trigger on a sealed chunk's table refuses the insert with V2C01.
Insert(w) ==
    /\ wpc[w] = "resolved"
    /\ wpc' = [wpc EXCEPT ![w] = IF cstate[wchunk[w]] = "SEALED" THEN "done" ELSE "inserted"]
    /\ UNCHANGED <<cstate, wchunk>>

\* Commit or rollback.
End(w) ==
    /\ wpc[w] = "inserted"
    /\ wpc' = [wpc EXCEPT ![w] = "done"]
    /\ UNCHANGED <<cstate, wchunk>>

\* v2_activate_next_chunk: the next chunk opens and the previous one starts closing.
Close(c) ==
    /\ cstate[c] = "OPEN" /\ c < MaxChunk
    /\ cstate' = [cstate EXCEPT ![c] = "CLOSING", ![c + 1] = "OPEN"]
    /\ UNCHANGED <<wpc, wchunk>>

\* v2_seal_chunks: CREATE TRIGGER takes a table lock that waits for transactions with inserts in
\* flight. The grace period is left out: the seal is safe however early it comes.
Seal(c) ==
    /\ cstate[c] = "CLOSING"
    /\ \A w \in Writers : wchunk[w] = c => wpc[w] # "inserted"
    /\ cstate' = [cstate EXCEPT ![c] = "SEALED"]
    /\ UNCHANGED <<wpc, wchunk>>

Next == (\E w \in Writers : Resolve(w) \/ Insert(w) \/ End(w)) \/ (\E c \in Chunks : Close(c) \/ Seal(c))

\* No row can commit into a sealed chunk: none is left uncommitted there.
SealHolds == \A w \in Writers : wpc[w] = "inserted" => cstate[wchunk[w]] # "SEALED"
====
