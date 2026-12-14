// Package v2 is the chunk exporter of the v2 engine (docs/plans/v2-phase1/06-offload.md): the
// controller that moves sealed chunks of the event log to the object store, drops their Postgres
// copy after the hot retention, expires their objects after the total retention and ages the block
// index copies. It is the v2 counterpart of v1's payload cutover job (ProcessPayloadCutovers in the
// task controller), with the division of work the v2 OLAP writer uses: one v2_process row of kind
// JOBS, the partitions divided between the live JOBS processes by rank.
package v2

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"golang.org/x/sync/errgroup"

	"github.com/hatchet-dev/hatchet/pkg/logger"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// partitionCount is the install-time number of partitions (see v2_partition).
const partitionCount = 64

// blockIndexAge is how long a chunk row keeps its block index copy (v2_age_chunk_block_indexes).
const blockIndexAge = 30 * 24 * time.Hour

type Opts struct {
	// Interval is the tick: the heartbeat and one pass over the owned partitions.
	Interval time.Duration
	// HotRetention is how long an uploaded chunk keeps its Postgres copy.
	HotRetention time.Duration
	// TotalRetention is how long a dropped chunk keeps its object; zero never expires.
	TotalRetention time.Duration
	// BlockSize is the uncompressed size at which the object's blocks are cut.
	BlockSize int
	// Concurrency is how many chunks this process exports at once.
	Concurrency int
}

type ChunkExporterOpt func(*chunkExporterOpts)

type chunkExporterOpts struct {
	v2   repov2.Repository
	l    *zerolog.Logger
	opts Opts
}

func WithRepositoryV2(r repov2.Repository) ChunkExporterOpt {
	return func(o *chunkExporterOpts) { o.v2 = r }
}

func WithLogger(l *zerolog.Logger) ChunkExporterOpt {
	return func(o *chunkExporterOpts) { o.l = l }
}

func WithOpts(opts Opts) ChunkExporterOpt {
	return func(o *chunkExporterOpts) { o.opts = opts }
}

type ChunkExporter struct {
	repo      repov2.Repository
	l         *zerolog.Logger
	opts      Opts
	processID uuid.UUID
}

func New(fs ...ChunkExporterOpt) (*ChunkExporter, error) {
	l := logger.NewDefaultLogger("chunk-exporter-v2")
	o := &chunkExporterOpts{l: &l}

	for _, f := range fs {
		f(o)
	}

	if o.v2 == nil {
		return nil, fmt.Errorf("v2 repository is required. use WithRepositoryV2")
	}

	if o.opts.Interval <= 0 || o.opts.HotRetention <= 0 || o.opts.BlockSize <= 0 || o.opts.Concurrency <= 0 {
		return nil, fmt.Errorf("the v2 export interval, hot retention, block size and concurrency must be positive")
	}

	nl := o.l.With().Str("service", "chunk-exporter-v2").Logger()

	return &ChunkExporter{repo: o.v2, l: &nl, opts: o.opts, processID: uuid.New()}, nil
}

// Start runs the exporter until the returned function is called; without an object store it
// starts nothing (chunks stay SEALED in Postgres).
func (e *ChunkExporter) Start() (func() error, error) {
	if !e.repo.Offload().Enabled() {
		e.l.Info().Msg("v2 chunk exporter: no object store configured, chunks stay in Postgres")
		return func() error { return nil }, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	// the heartbeat on its own ticker: an export batch may run longer than the process TTL
	go func() {
		ticker := time.NewTicker(e.opts.Interval)
		defer ticker.Stop()

		for {
			e.heartbeat(ctx)

			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	go func() {
		defer close(done)

		ticker := time.NewTicker(e.opts.Interval)
		defer ticker.Stop()

		for {
			e.tick(ctx)

			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	e.l.Info().Str("process_id", e.processID.String()).Dur("hot_retention", e.opts.HotRetention).Msg("v2 chunk exporter started")

	return func() error {
		cancel()
		<-done

		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()

		return e.repo.Scheduler().DeleteProcess(stopCtx, e.processID)
	}, nil
}

func (e *ChunkExporter) heartbeat(ctx context.Context) {
	if !e.repo.Tenants().Any(ctx) {
		return
	}

	if err := e.repo.Scheduler().HeartbeatProcess(ctx, e.processID, sqlcv2.V2ProcessKindJOBS, 3*e.opts.Interval); err != nil {
		e.l.Error().Err(err).Msg("v2 chunk exporter: could not heartbeat")
	}
}

// tick takes this process's share of the partitions and runs the lifecycle on them: exports,
// drops, expiries, then the aging by the first process only.
func (e *ChunkExporter) tick(ctx context.Context) {
	if !e.repo.Tenants().Any(ctx) {
		return
	}

	sched := e.repo.Scheduler()
	live, err := sched.ListLiveProcesses(ctx, sqlcv2.V2ProcessKindJOBS)

	if err != nil {
		e.l.Error().Err(err).Msg("v2 chunk exporter: could not list the live JOBS processes")
		return
	}

	rank := slices.Index(live, e.processID)

	if rank < 0 {
		return
	}

	var owned []int16

	for p := 0; p < partitionCount; p++ {
		if p%len(live) == rank {
			owned = append(owned, int16(p)) // nolint:gosec
		}
	}

	e.export(ctx, owned)

	if dropped, err := e.repo.Offload().DropChunkTables(ctx, owned, e.opts.HotRetention); err != nil {
		e.l.Error().Err(err).Msg("v2 chunk exporter: could not drop chunk tables")
	} else if len(dropped) > 0 {
		e.l.Info().Ints64("chunks", dropped).Msg("v2 chunk exporter: dropped the Postgres copy of uploaded chunks")
	}

	if e.opts.TotalRetention > 0 {
		if expired, err := e.repo.Offload().ExpireChunks(ctx, owned, e.opts.TotalRetention); err != nil {
			e.l.Error().Err(err).Msg("v2 chunk exporter: could not expire chunks")
		} else if len(expired) > 0 {
			e.l.Info().Ints64("chunks", expired).Msg("v2 chunk exporter: expired chunks")
		}
	}

	if rank == 0 {
		if n, err := e.repo.Offload().AgeBlockIndexes(ctx, time.Now().Add(-blockIndexAge)); err != nil {
			e.l.Error().Err(err).Msg("v2 chunk exporter: could not age block indexes")
		} else if n > 0 {
			e.l.Info().Int("chunks", n).Msg("v2 chunk exporter: aged block indexes")
		}
	}
}

// export uploads the sealed chunks of the owned partitions, oldest first, Concurrency at a time.
func (e *ChunkExporter) export(ctx context.Context, owned []int16) {
	sealed, err := e.repo.Offload().ListSealedChunks(ctx, owned)

	if err != nil {
		e.l.Error().Err(err).Msg("v2 chunk exporter: could not list sealed chunks")
		return
	}

	if len(sealed) == 0 {
		return
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(e.opts.Concurrency)

	for _, chunkID := range sealed {
		g.Go(func() error {
			start := time.Now()
			res, err := e.repo.Offload().ExportChunk(gctx, chunkID, e.opts.BlockSize)

			if err != nil {
				// the chunk stays SEALED: the next tick tries again (a chunk another process is
				// exporting right now is simply not ours this tick)
				if !errors.Is(err, repov2.ErrChunkBusy) {
					e.l.Error().Err(err).Int64("chunk_id", chunkID).Msg("v2 chunk exporter: export failed")
				}

				return nil
			}

			e.l.Info().Int64("chunk_id", chunkID).Int64("events", res.Events).Int64("topics", res.Topics).Int("blocks", res.Blocks).
				Int64("raw_bytes", res.RawBytes).Int64("object_bytes", res.ObjectBytes).Dur("took", time.Since(start)).Msg("v2 chunk exporter: uploaded chunk")

			return nil
		})
	}

	_ = g.Wait()
}
