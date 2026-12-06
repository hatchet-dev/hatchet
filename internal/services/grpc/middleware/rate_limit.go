package middleware

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"golang.org/x/time/rate"

	"github.com/hatchet-dev/hatchet/pkg/analytics"
)

type HatchetApiTokenRateLimiter struct {
	eventsLimiter     *rate.Limiter
	dispatcherLimiter *rate.Limiter
	workflowLimiter   *rate.Limiter
	adminV1Limiter    *rate.Limiter
	otelColLimiter    *rate.Limiter
	streamsLimiter    *rate.Limiter
}

type HatchetRateLimiter struct {
	mu           sync.Mutex
	rateLimiters map[string]*HatchetApiTokenRateLimiter
	rate         rate.Limit
	burst        int
	l            *zerolog.Logger
}

func (rl *HatchetRateLimiter) GetOrCreateTenantRateLimiter(rateLimitToken string) *HatchetApiTokenRateLimiter {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if _, ok := rl.rateLimiters[rateLimitToken]; !ok {
		rl.rateLimiters[rateLimitToken] = &HatchetApiTokenRateLimiter{
			eventsLimiter:   rate.NewLimiter(rl.rate, rl.burst),
			workflowLimiter: rate.NewLimiter(rl.rate, rl.burst),
			adminV1Limiter:  rate.NewLimiter(rl.rate, rl.burst),
			streamsLimiter:  rate.NewLimiter(rl.rate, rl.burst),
			// 10x the rate for dispatcher and otelcol
			dispatcherLimiter: rate.NewLimiter(rl.rate*10, rl.burst*10),
			otelColLimiter:    rate.NewLimiter(rl.rate*10, rl.burst*10),
		}
	}

	return rl.rateLimiters[rateLimitToken]
}

func NewHatchetRateLimiter(r rate.Limit, b int, l *zerolog.Logger) *HatchetRateLimiter {
	l.Info().Msgf("grpc rate limit set to %v per second with a burst of %v (10X rate for Dispatcher)", r, b)
	return &HatchetRateLimiter{
		rateLimiters: make(map[string]*HatchetApiTokenRateLimiter),
		rate:         r,
		burst:        b,
		l:            l,
	}
}

// Limit is called before each request is processed. It should return an error if rate-limited.
// procedure is the full method name, for example /Dispatcher/Register.
func (r *HatchetRateLimiter) Limit(ctx context.Context, procedure string) error {
	return r.LimitN(ctx, procedure, 1)
}

// LimitN takes n tokens at once from the caller's bucket for procedure. Asking for more tokens
// than the bucket holds is an invalid argument rather than exhaustion, since no retry can succeed.
func (r *HatchetRateLimiter) LimitN(ctx context.Context, procedure string, n int) error {
	rateLimitToken, ok := ctx.Value(analytics.APITokenIDKey).(uuid.UUID)

	if !ok || rateLimitToken == uuid.Nil {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("no rate limit token found"))
	}

	limiter, name, exceeded := r.bucket(rateLimitToken.String(), procedure)

	if limiter == nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("service %s not recognized", procedure))
	}

	if n > limiter.Burst() {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("request needs %d %s rate limit tokens, over the burst of %d", n, name, limiter.Burst()))
	}

	if !limiter.AllowN(time.Now(), n) {
		r.l.Info().Ctx(ctx).Msgf("%s rate limit (%v per second) exceeded", name, limiter.Limit())
		return connect.NewError(connect.CodeResourceExhausted, errors.New(exceeded))
	}

	return nil
}

// bucket returns the token's limiter for procedure, its name in logs and the message clients
// receive when it is exhausted. The limiter is nil for an unrecognized procedure.
func (r *HatchetRateLimiter) bucket(rateLimitToken, procedure string) (limiter *rate.Limiter, name, exceeded string) {
	limiters := r.GetOrCreateTenantRateLimiter(rateLimitToken)

	switch matchServiceName(procedure) {
	case "dispatcher":
		return limiters.dispatcherLimiter, "dispatcher", "dispatcher rate limit exceeded"
	case "events":
		return limiters.eventsLimiter, "ingest", "ingest rate limit exceeded"
	case "workflow":
		return limiters.workflowLimiter, "workflow", "admin rate limit exceeded"
	case "admin":
		return limiters.adminV1Limiter, "admin", "admin rate limit exceeded"
	case "otelcol":
		return limiters.otelColLimiter, "otel collector", "otel collector rate limit exceeded"
	case "streams":
		return limiters.streamsLimiter, "streams", "streams rate limit exceeded"
	default:
		return nil, "", ""
	}
}

func matchServiceName(name string) string {
	switch {
	case strings.HasPrefix(name, "/Dispatcher"):
		return "dispatcher"
	case strings.HasPrefix(name, "/v1.V1Dispatcher"):
		return "dispatcher"
	case strings.HasPrefix(name, "/v1.OperatorService"):
		// operators running outside the engine share the dispatcher bucket
		return "dispatcher"
	case strings.HasPrefix(name, "/EventsService"):
		return "events"
	case strings.HasPrefix(name, "/WorkflowService"):
		return "workflow"
	case strings.HasPrefix(name, "/v1.AdminService"):
		return "admin"
	case strings.HasPrefix(name, "/v1.V1Streams"):
		return "streams"
	case strings.HasPrefix(name, "/opentelemetry.proto.collector"):
		return "otelcol"
	default:
		return "unknown"
	}
}
