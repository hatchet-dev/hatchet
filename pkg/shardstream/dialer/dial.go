// Package dialer maintains one outbound operator connection per shard.
package dialer

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/shardstream"
	"github.com/hatchet-dev/hatchet/pkg/shardstream/handlers"
)

// streamDialerLockID is the session advisory lock held by the one API replica
// that dials. The control plane keeps a single link per shard, so a second
// replica would close the first stream and the two would take turns forever.
const streamDialerLockID int64 = 0x7368617264537472 // ASCII "sharDStr"

// consecutiveDialFailuresBeforeErrorLog keeps a brief control plane outage, which every shard
// recovers from within a few retries, from logging an error on each of them.
const consecutiveDialFailuresBeforeErrorLog = 5

// Start runs the shard stream until its returned stop function is called.
// Stop waits for the leader to release its database connection before pool shutdown.
func Start(sc *server.ServerConfig) func() {
	if !sc.ShardStream.Enabled {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		cfg := sc.ShardStream
		run(ctx, sc, cfg, handlers.New(sc, cfg.Meters, cfg.UptimeURL))
	}()
	return func() {
		cancel()
		<-done
	}
}

// RunEnrolled uses only the credential committed with the installation binding.
// A fleet endpoint supplied by the environment must not override that binding.
func RunEnrolled(ctx context.Context, sc *server.ServerConfig) {
	run(ctx, sc, server.ShardStreamConfig{}, handlers.Enrolled(sc))
}

func run(ctx context.Context, sc *server.ServerConfig, config server.ShardStreamConfig, functions map[string]shardstream.Handler) {
	l := zerolog.Nop()
	if sc.Logger != nil {
		l = sc.Logger.With().Str("service", "shard-stream").Logger()
	}
	syncRepo := sc.V1.Sync()

	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		leaderCtx, release, leader, err := lockStreamDialer(ctx, syncRepo)
		if err != nil {
			l.Error().Err(err).Msg("shard stream dialer lock failed")
			if !wait(ctx, &backoff) {
				return
			}
			continue
		}
		if !leader {
			if !sleep(ctx, time.Second) {
				return
			}
			continue
		}

		dialLeader(leaderCtx, &l, syncRepo, config, functions, &backoff)
		release()
	}
}

func dialLeader(ctx context.Context, l *zerolog.Logger, syncRepo repository.SyncRepository, config server.ShardStreamConfig, handlers map[string]shardstream.Handler, backoff *time.Duration) {
	consecutiveDialFailures := 0

	for {
		if ctx.Err() != nil {
			return
		}
		token, streamURL, ok, err := Credential(ctx, syncRepo, config)
		if err != nil {
			l.Error().Err(err).Msg("shard stream credential lookup failed")
			if !wait(ctx, backoff) {
				return
			}
			continue
		}
		if !ok {
			if !wait(ctx, backoff) {
				return
			}
			continue
		}
		err = shardstream.Dial(ctx, streamURL, token, func(ctx context.Context, function string, payload json.RawMessage) (json.RawMessage, error) {
			handler, found := handlers[function]
			if !found {
				return nil, fmt.Errorf("unknown function %s", function)
			}
			return handler(ctx, function, payload)
		})
		if ctx.Err() != nil {
			return
		}
		// A stream the control plane accepted has already succeeded. The next
		// dial starts at 1s even when the read then failed. A dial that never
		// connected keeps the backoff.
		if err == nil || shardstream.Accepted(err) {
			*backoff = time.Second
			consecutiveDialFailures = 0
		}
		if err != nil {
			consecutiveDialFailures++
			level := zerolog.WarnLevel
			if consecutiveDialFailures >= consecutiveDialFailuresBeforeErrorLog {
				level = zerolog.ErrorLevel
			}
			l.WithLevel(level).Err(err).Int("consecutive_failures", consecutiveDialFailures).Msg("shard stream dial failed")
			if !wait(ctx, backoff) {
				return
			}
			continue
		}
		l.Info().Msg("shard stream closed")
		if !sleep(ctx, time.Second) {
			return
		}
	}
}

// Credential prefers a complete configured pair. Otherwise both values come
// from the same stored record so bootstrap can take effect without a restart.
func Credential(ctx context.Context, syncRepo repository.SyncRepository, config server.ShardStreamConfig) (token, streamURL string, ok bool, err error) {
	if config.Token != "" && config.URL != "" {
		return config.Token, config.URL, true, nil
	}
	return syncRepo.GetShardStreamCredential(ctx, syncRepo.Pool())
}

func lockStreamDialer(ctx context.Context, syncRepo repository.SyncRepository) (context.Context, func(), bool, error) {
	pooled, err := syncRepo.Pool().Acquire(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	var locked bool
	if err := pooled.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, streamDialerLockID).Scan(&locked); err != nil {
		pooled.Release()
		return nil, nil, false, err
	}
	if !locked {
		pooled.Release()
		return nil, nil, false, nil
	}
	// Leadership lasts for the session. Free the shared checkout for credential
	// reads and shard calls, even when the shared bucket has only one slot.
	conn := pooled.Hijack()
	leaderCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		watchDialerLock(leaderCtx, conn, cancel)
	}()
	release := func() {
		cancel()
		<-stopped
		unlockCtx, unlockCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer unlockCancel()
		_, _ = conn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, streamDialerLockID)
		_ = conn.Close(unlockCtx)
	}
	return leaderCtx, release, true, nil
}

func watchDialerLock(ctx context.Context, conn *pgx.Conn, cancel context.CancelFunc) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := conn.Ping(ctx); err != nil {
				cancel()
				return
			}
		}
	}
}

func wait(ctx context.Context, backoff *time.Duration) bool {
	if !sleep(ctx, *backoff) {
		return false
	}
	if *backoff < 30*time.Second {
		*backoff *= 2
	}
	return true
}

func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
