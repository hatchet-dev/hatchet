package grpc

import (
	"context"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	grpcgo "google.golang.org/grpc"
	"google.golang.org/grpc/peer"

	dispatchercontracts "github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
)

type heldStreamDispatcher struct {
	fakeDispatcher
	release chan struct{}
}

func (d *heldStreamDispatcher) ListenV2(ctx context.Context, _ *dispatchercontracts.WorkerListenRequest, stream *connect.ServerStream[dispatchercontracts.AssignedAction]) error {
	if err := stream.Send(&dispatchercontracts.AssignedAction{ActionId: "first"}); err != nil {
		return err
	}

	select {
	case <-d.release:
	case <-ctx.Done():
		return ctx.Err()
	}

	return stream.Send(&dispatchercontracts.AssignedAction{ActionId: "last"})
}

type trackedConn struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

func (c *trackedConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

type fakeClock struct {
	unixNano atomic.Int64
}

func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.unixNano.Store(time.Now().UnixNano())
	return c
}

func (c *fakeClock) now() time.Time {
	return time.Unix(0, c.unixNano.Load())
}

func (c *fakeClock) advance(d time.Duration) {
	c.unixNano.Add(int64(d))
}

type connAgeEnv struct {
	client dispatchercontracts.DispatcherClient
	disp   *heldStreamDispatcher
	clock  *fakeClock
	mu     sync.Mutex
	conns  []*trackedConn
}

func startConnAgeServer(t *testing.T, tr transport, pki *testPKI, maxAge time.Duration) *connAgeEnv {
	t.Helper()

	clock := newFakeClock()
	env := &connAgeEnv{
		disp:  &heldStreamDispatcher{release: make(chan struct{})},
		clock: clock,
	}

	server := startTestServer(t, tr, pki, 1_000_000,
		WithDispatcher(env.disp),
		WithMaxConnectionAge(maxAge),
		func(opts *ServerOpts) { opts.now = clock.now },
	)

	conn := server.dial(t, tr, pki, tr.clientCert, grpcgo.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}

		tc := &trackedConn{Conn: raw, closed: make(chan struct{})}

		env.mu.Lock()
		env.conns = append(env.conns, tc)
		env.mu.Unlock()

		return tc, nil
	}))

	env.client = dispatchercontracts.NewDispatcherClient(conn)

	return env
}

func (e *connAgeEnv) dialed() []*trackedConn {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.conns)
}

func (e *connAgeEnv) register(t *testing.T, ctx context.Context) int {
	t.Helper()

	var p peer.Peer

	_, err := e.client.Register(ctx, &dispatchercontracts.WorkerRegisterRequest{WorkerName: "w"}, grpcgo.Peer(&p))
	require.NoError(t, err)

	i := slices.IndexFunc(e.dialed(), func(c *trackedConn) bool { return c.LocalAddr().String() == p.LocalAddr.String() })
	require.NotEqual(t, -1, i)

	return i
}

func TestMaxConnectionAge(t *testing.T) {
	pki := newTestPKI(t)

	for _, tr := range transports() {
		t.Run(tr.name+"/disabled", func(t *testing.T) {
			env := startConnAgeServer(t, tr, pki, 0)
			ctx := authCtx(t, validToken)

			for range 5 {
				assert.Equal(t, 0, env.register(t, ctx))
				env.clock.advance(time.Hour)
			}

			assert.Len(t, env.dialed(), 1)
		})

		t.Run(tr.name+"/retires_on_unary_only_and_drains_streams", func(t *testing.T) {
			const maxAge = time.Minute

			env := startConnAgeServer(t, tr, pki, maxAge)
			ctx := authCtx(t, validToken)

			// Establish connection 0 before the deadline, then advance past maxAge + 20% jitter.
			require.Equal(t, 0, env.register(t, ctx))
			env.clock.advance(2 * maxAge)

			// Opening server and bidi streams on the aged connection must not trigger GOAWAY.
			listen, err := env.client.ListenV2(ctx, &dispatchercontracts.WorkerListenRequest{WorkerId: "w"})
			require.NoError(t, err)
			msg, err := listen.Recv()
			require.NoError(t, err)
			require.Equal(t, "first", msg.ActionId)

			bidi, err := env.client.SubscribeToWorkflowRuns(ctx)
			require.NoError(t, err)
			require.NoError(t, bidi.Send(&dispatchercontracts.SubscribeToWorkflowRunsRequest{WorkflowRunId: "run"}))
			_, err = bidi.Recv()
			require.NoError(t, err)

			require.Len(t, env.dialed(), 1)

			// The next unary call still runs on connection 0 and triggers retirement.
			require.Equal(t, 0, env.register(t, ctx))

			deadline := time.Now().Add(5 * time.Second)
			for env.register(t, ctx) != 1 {
				require.True(t, time.Now().Before(deadline), "unary calls never moved off connection 0")
				time.Sleep(10 * time.Millisecond)
			}

			conns := env.dialed()
			require.Len(t, conns, 2)

			// Connection 0 stays open while its streams are still active, and streams keep working.
			select {
			case <-conns[0].closed:
				t.Fatal("retired connection closed while streams were still open")
			default:
			}

			require.NoError(t, bidi.CloseSend())
			_, err = bidi.Recv()
			require.ErrorIs(t, err, io.EOF)

			close(env.disp.release)
			msg, err = listen.Recv()
			require.NoError(t, err)
			assert.Equal(t, "last", msg.ActionId)
			_, err = listen.Recv()
			require.ErrorIs(t, err, io.EOF)

			// Once the last stream finishes, the retired connection closes while connection 1 stays open.
			select {
			case <-conns[0].closed:
			case <-time.After(5 * time.Second):
				t.Fatal("retired connection did not close after streams ended")
			}

			assert.Equal(t, 1, env.register(t, ctx))
		})
	}
}
