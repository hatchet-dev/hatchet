package shardstream

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCallRoundTrip(t *testing.T) {
	accepted := make(chan *Caller, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		caller, err := Accept(w, r)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		accepted <- caller
		<-caller.Done()
	}))
	t.Cleanup(server.Close)

	done := make(chan error, 1)
	go func() {
		done <- Dial(context.Background(), server.URL, "secret", func(_ context.Context, function string, payload json.RawMessage) (json.RawMessage, error) {
			if function != "create-shard-tenant" {
				t.Errorf("function = %s", function)
			}
			var body map[string]string
			if err := json.Unmarshal(payload, &body); err != nil {
				return nil, err
			}
			return json.Marshal(map[string]string{"echo": body["name"]})
		}, nil)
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
	server.CloseClientConnections()
}

func TestCloseDisconnectsStreamAndReleasesPendingCall(t *testing.T) {
	accepted := make(chan *Caller, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, err := Accept(w, r)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		accepted <- caller
		<-caller.Done()
	}))
	t.Cleanup(server.Close)

	dialCtx, dialCancel := context.WithCancel(context.Background())
	t.Cleanup(dialCancel)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Dial(dialCtx, server.URL, "test-token", func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return json.RawMessage(`{}`), nil
		}, nil)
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
	err := Dial(ctx, "http://example.com/api/v1/control-plane/shard-stream", "hss_secret", nil, nil)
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
		err := Dial(ctx, rawURL, "hss_secret", nil, nil)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "refusing to send the credential")
	}
}

func TestCancellingACallLeavesTheHandlerRunning(t *testing.T) {
	accepted := make(chan *Caller, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, err := Accept(w, r)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		accepted <- caller
		<-caller.Done()
	}))
	t.Cleanup(server.Close)

	started := make(chan struct{})
	release := make(chan struct{})
	handlerDone := make(chan struct{})
	dialCtx, dialCancel := context.WithCancel(context.Background())
	t.Cleanup(dialCancel)
	go func() {
		_ = Dial(dialCtx, server.URL, "hss_secret", func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				t.Errorf("handler context ended: %v", ctx.Err())
			}
			close(handlerDone)
			return json.RawMessage(`{}`), nil
		}, nil)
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

func TestReadDeadlineCutsOffASilentPeer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	client, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	server, err := listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })

	wrapped := &readDeadlineConn{Conn: client, timeout: 100 * time.Millisecond}
	started := time.Now()
	_, err = wrapped.Read(make([]byte, 1))
	require.Error(t, err)
	require.Less(t, time.Since(started), time.Second)
}

func TestDialReturnsCredentialRejection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "credential is invalid", http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := Dial(ctx, server.URL, "hss_revoked", nil, nil)
	require.ErrorContains(t, err, "http 401")
	require.False(t, Accepted(err))
}

func TestDialReportsAnAcceptedStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not-json\n"))
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := Dial(ctx, server.URL, "hss_test", nil, nil)
	require.ErrorContains(t, err, "decode call")
	require.True(t, Accepted(err))
}

func TestDialCancellationUnblocksRequestWriter(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- Dial(ctx, server.URL, "hss_test", nil, nil) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("dial did not reach the server")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancellation left the request writer blocked")
	}
}
