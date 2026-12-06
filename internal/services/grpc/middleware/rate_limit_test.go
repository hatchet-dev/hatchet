package middleware

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	grpcmiddleware "github.com/hatchet-dev/hatchet/pkg/grpc/middleware"
)

func TestMatchServiceName(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{name: "/Dispatcher/Listen", want: "dispatcher"},
		{name: "/v1.V1Dispatcher/DurableTask", want: "dispatcher"},
		{name: "/v1.OperatorService/Listen", want: "dispatcher"},
		{name: "/v1.OperatorService/SendStepActionEvent", want: "dispatcher"},
		{name: "/EventsService/Push", want: "events"},
		{name: "/WorkflowService/PutWorkflow", want: "workflow"},
		{name: "/v1.AdminService/PutWorkflow", want: "admin"},
		{name: "/opentelemetry.proto.collector.trace.v1.TraceService/Export", want: "otelcol"},
		{name: "/v1.V1Streams/Publish", want: "streams"},
		{name: "/v1.V1Streams/Subscribe", want: "streams"},
		{name: "/something.Else/Method", want: "unknown"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchServiceName(tc.name); got != tc.want {
				t.Fatalf("matchServiceName(%q) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

// hourly refills nothing within a test, so a bucket only holds its burst.
var hourly = rate.Every(time.Hour)

func TestLimitNTakesTokensAtOnce(t *testing.T) {
	l := zerolog.Nop()
	limiter := NewHatchetRateLimiter(hourly, 10, &l)
	ctx := context.WithValue(context.Background(), analytics.APITokenIDKey, testTokenID)

	require.NoError(t, limiter.LimitN(ctx, "/EventsService/BulkPutLog", 4))
	require.NoError(t, limiter.LimitN(ctx, "/EventsService/BulkPutLog", 6))

	err := limiter.Limit(ctx, "/EventsService/PutLog")
	assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	assert.Equal(t, "ingest rate limit exceeded", errorMessage(err))
}

// A charge the bucket can never hold is rejected without spending the tokens it does hold.
func TestLimitNOverTheBurstIsInvalid(t *testing.T) {
	l := zerolog.Nop()
	limiter := NewHatchetRateLimiter(hourly, 10, &l)
	ctx := context.WithValue(context.Background(), analytics.APITokenIDKey, testTokenID)

	err := limiter.LimitN(ctx, "/EventsService/BulkPutLog", 11)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	require.NoError(t, limiter.LimitN(ctx, "/EventsService/BulkPutLog", 10))
}

func TestGateLetsTheHandlerChargeTheAdmittingBucket(t *testing.T) {
	// the dispatcher bucket holds ten times the burst
	ts := startTestServer(t, nil, hourly, 1)

	_, err := ts.client().Register(authContext(testToken), &contracts.WorkerRegisterRequest{WorkerName: "w"})
	require.NoError(t, err)

	ctx := *ts.dispatcher.lastCtx.Load().(*context.Context)

	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(grpcmiddleware.ChargeRateLimit(ctx, 11)))

	require.NoError(t, grpcmiddleware.ChargeRateLimit(ctx, 9))

	exhausted := grpcmiddleware.ChargeRateLimit(ctx, 1)
	assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(exhausted))
	assert.Equal(t,
		"/Dispatcher/Register is rejected by grpc_ratelimit middleware, please retry later. rpc error: code = ResourceExhausted desc = dispatcher rate limit exceeded",
		errorMessage(exhausted),
	)
}

func TestChargeRateLimitWithoutAGateIsFree(t *testing.T) {
	require.NoError(t, grpcmiddleware.ChargeRateLimit(context.Background(), 1000))
}
