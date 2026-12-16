package shardmanaged

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/shardstream"
)

// Fleet and enrolled replicas must contend for the same session lock. A second
// connection would displace the first stream for this shard.
const streamDialerLockID int64 = 0x7368617264537472

// Dial blocks until ctx is canceled. Only the encrypted credential persisted
// during enrollment can start a stream; bootstrap and fleet tokens are ignored.
func Dial(ctx context.Context, repo repository.SyncRepository, logger *zerolog.Logger) {
	identity := NewIdentity(repo, logger)
	DialWithHandlers(ctx, repo, identity.l, func(ctx context.Context) (string, string, bool, error) {
		return repo.GetShardStreamCredential(ctx, repo.Pool())
	}, identity.Handlers())
}

// CredentialSource returns the current token and URL on every reconnect.
type CredentialSource func(context.Context) (token, streamURL string, ok bool, err error)

// DialWithHandlers lets the fleet supply its own credential source and
// additional operations while sharing leader election and reconnect behavior.
func DialWithHandlers(ctx context.Context, repo repository.SyncRepository, logger *zerolog.Logger, credential CredentialSource, handlers map[string]shardstream.Handler) {
	l := zerolog.Nop()
	if logger != nil {
		l = logger.With().Str("service", "shard-stream").Logger()
	}
	dispatch := func(ctx context.Context, function string, payload json.RawMessage) (json.RawMessage, error) {
		handler, ok := handlers[function]
		if !ok {
			return nil, fmt.Errorf("unknown function %s", function)
		}
		return handler(ctx, function, payload)
	}

	backoff := time.Second
	for ctx.Err() == nil {
		leaderCtx, release, leader, err := lockStreamDialer(ctx, repo)
		switch {
		case err != nil:
			l.Error().Err(err).Msg("shard stream dialer lock failed")
			wait(ctx, &backoff)
		case !leader:
			sleep(ctx, time.Second)
		default:
			dialLeader(leaderCtx, &l, credential, dispatch, &backoff)
			release()
		}
	}
}

func dialLeader(ctx context.Context, l *zerolog.Logger, credential CredentialSource, dispatch shardstream.Handler, backoff *time.Duration) {
	for ctx.Err() == nil {
		token, streamURL, ok, err := credential(ctx)
		if err != nil || !ok {
			if err != nil {
				l.Error().Err(err).Msg("shard stream credential lookup failed")
			}
			wait(ctx, backoff)
			continue
		}
		err = shardstream.Dial(ctx, streamURL, token, dispatch, nil)
		if ctx.Err() != nil {
			return
		}
		// A read error on an accepted stream is not a failed connection attempt.
		if err == nil || shardstream.Accepted(err) {
			*backoff = time.Second
		}
		if err != nil {
			l.Error().Err(err).Msg("shard stream dial failed")
			wait(ctx, backoff)
		} else {
			l.Info().Msg("shard stream closed")
			sleep(ctx, time.Second)
		}
	}
}

func lockStreamDialer(ctx context.Context, repo repository.SyncRepository) (context.Context, func(), bool, error) {
	conn, err := repo.Pool().Acquire(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, streamDialerLockID).Scan(&locked); err != nil {
		conn.Release()
		return nil, nil, false, err
	}
	if !locked {
		conn.Release()
		return nil, nil, false, nil
	}

	// A lifetime advisory lock must not occupy the last shared checkout on
	// small installations. Closing this dedicated session releases the lock
	// without ever returning a locked connection to the pool.
	session := conn.Hijack()
	leaderCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		defer cancel()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-leaderCtx.Done():
				return
			case <-ticker.C:
				pingCtx, stop := context.WithTimeout(leaderCtx, 5*time.Second)
				err := session.Ping(pingCtx)
				stop()
				if err != nil {
					return
				}
			}
		}
	}()
	release := func() {
		cancel()
		<-stopped
		closeCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		_ = session.Close(closeCtx)
	}
	return leaderCtx, release, true, nil
}

func wait(ctx context.Context, backoff *time.Duration) {
	sleep(ctx, *backoff)
	*backoff = min(*backoff*2, 30*time.Second)
}

func sleep(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
