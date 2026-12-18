package shardstream

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type testService struct {
	UnimplementedShardStreamServer
	connect func(ShardStream_ConnectServer) error
}

func (s *testService) Connect(stream ShardStream_ConnectServer) error { return s.connect(stream) }
func serve(t *testing.T, connect func(ShardStream_ConnectServer) error) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := NewGRPCServer(&testService{connect: connect})
	go func() { _ = server.Serve(l) }()
	t.Cleanup(server.Stop)
	return "http://" + l.Addr().String()
}
func testEndpoint(t *testing.T, accepted chan *Caller) string {
	t.Helper()
	return serve(t, func(stream ShardStream_ConnectServer) error {
		caller, err := AcceptGRPC(stream)
		if err != nil {
			return err
		}
		accepted <- caller
		<-caller.Done()
		return nil
	}) + Path
}

func TestCallRoundTrip(t *testing.T) {
	accepted := make(chan *Caller, 1)
	endpoint := testEndpoint(t, accepted)

	done := make(chan error, 1)
	go func() {
		done <- Dial(context.Background(), endpoint, "secret", func(_ context.Context, function string, payload json.RawMessage) (json.RawMessage, error) {
			if function != "create-shard-tenant" {
				t.Errorf("function = %s", function)
			}
			var body map[string]string
			if err := json.Unmarshal(payload, &body); err != nil {
				return nil, err
			}
			return json.Marshal(map[string]string{"echo": body["name"]})
		})
	}()

	var caller *Caller
	select {
	case caller = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("dial did not connect")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := caller.Call(ctx, "create-shard-tenant", json.RawMessage(`{"name":"acme"}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"echo":"acme"}`, string(got))
	caller.Close()
	require.Error(t, <-done)
}

func TestCloseDisconnectsStreamAndReleasesPendingCall(t *testing.T) {
	accepted := make(chan *Caller, 1)
	endpoint := testEndpoint(t, accepted)

	dialCtx, dialCancel := context.WithCancel(context.Background())
	t.Cleanup(dialCancel)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Dial(dialCtx, endpoint, "test-token", func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return json.RawMessage(`{}`), nil
		})
	}()
	var caller *Caller
	select {
	case caller = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("dial did not connect")
	}

	callCtx, callCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer callCancel()
	callDone := make(chan error, 1)
	go func() {
		_, err := caller.Call(callCtx, "test-call", nil)
		callDone <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("call did not reach the shard")
	}

	caller.Close()
	caller.Close()
	select {
	case err := <-callDone:
		require.Error(t, err)
		require.NotEqual(t, context.DeadlineExceeded, err)
	case <-time.After(time.Second):
		t.Fatal("closing the stream did not release its pending call")
	}
	_, err := caller.Call(context.Background(), "test-call", nil)
	require.Error(t, err)
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("closing the caller did not disconnect Dial")
	}
}

func TestDialRejectsCleartextCredential(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := Dial(ctx, "http://example.com/api/v1/control-plane/shard-stream", "hss_secret", nil)
	require.ErrorContains(t, err, "refusing to send the credential")
}

func TestDialAllowsLoopbackAndHTTPS(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, rawURL := range []string{
		"http://127.0.0.1:1/api/v1/control-plane/shard-stream",
		"http://localhost:1/api/v1/control-plane/shard-stream",
		"http://[::1]:1/api/v1/control-plane/shard-stream",
		"https://127.0.0.1:1/api/v1/control-plane/shard-stream",
	} {
		err := Dial(ctx, rawURL, "hss_secret", nil)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "refusing to send the credential")
	}
}

func TestExpiredQueuedCallSkipsHandler(t *testing.T) {
	accepted := make(chan *Caller, 1)
	endpoint := testEndpoint(t, accepted)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = Dial(ctx, endpoint, "test", func(ctx context.Context, name string, _ json.RawMessage) (json.RawMessage, error) {
			switch name {
			case "block":
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			case "expired":
				t.Error("started a queued call after its deadline")
			}
			return nil, nil
		})
	}()
	var caller *Caller
	select {
	case caller = <-accepted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	first := make(chan error, 1)
	go func() {
		_, err := caller.Call(ctx, "block", nil)
		first <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	_, err := caller.Call(short, "expired", nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorAs(t, err, new(*UnconfirmedError), "call must have reached the sender")
	close(release)
	require.NoError(t, <-first)
	// Calls are ordered, so this reply proves the shard passed the expired call.
	_, err = caller.Call(ctx, "next", nil)
	require.NoError(t, err)
}

func TestCancellingACallLeavesTheHandlerRunning(t *testing.T) {
	accepted := make(chan *Caller, 1)
	endpoint := testEndpoint(t, accepted)

	started := make(chan struct{})
	release := make(chan struct{})
	handlerDone := make(chan struct{})
	dialCtx, dialCancel := context.WithCancel(context.Background())
	t.Cleanup(dialCancel)
	go func() {
		_ = Dial(dialCtx, endpoint, "hss_secret", func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				t.Errorf("handler context ended: %v", ctx.Err())
			}
			close(handlerDone)
			return json.RawMessage(`{}`), nil
		})
	}()

	var caller *Caller
	select {
	case caller = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("dial did not connect")
	}
	callCtx, callCancel := context.WithCancel(context.Background())
	callDone := make(chan error, 1)
	go func() {
		_, err := caller.Call(callCtx, "test-call", nil)
		callDone <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("call did not reach the shard")
	}
	callCancel()
	select {
	case err := <-callDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancelling the call did not return")
	}
	select {
	case <-handlerDone:
		t.Fatal("cancelling the call stopped the handler")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case <-handlerDone:
	case <-time.After(time.Second):
		t.Fatal("handler did not finish after it was released")
	}
	dialCancel()
}

func TestDialReturnsCredentialRejection(t *testing.T) {
	endpoint := serve(t, func(stream ShardStream_ConnectServer) error {
		assert.Equal(t, []string{"Bearer test"}, metadata.ValueFromIncomingContext(stream.Context(), "authorization"))
		return status.Error(codes.Unauthenticated, "rejected")
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := Dial(ctx, endpoint+Path, "test", nil)
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	require.False(t, Accepted(err))
}

func TestPersistedURLUsesGRPC(t *testing.T) {
	endpoint := serve(t, func(stream ShardStream_ConnectServer) error {
		return stream.Send(&Invocation{})
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := Dial(ctx, endpoint+"/api/v1/control-plane/shard-stream", "test", nil)
	require.True(t, Accepted(err), "%v", err)
}

func TestDialCancellationBeforeAcknowledgement(t *testing.T) {
	started := make(chan struct{})
	endpoint := serve(t, func(stream ShardStream_ConnectServer) error {
		close(started)
		<-stream.Context().Done()
		return stream.Context().Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Dial(ctx, endpoint, "test", nil) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no connection")
	}
	cancel()
	select {
	case err := <-done:
		require.Equal(t, codes.Canceled, status.Code(err))
	case <-time.After(time.Second):
		t.Fatal("dial blocked")
	}
}
