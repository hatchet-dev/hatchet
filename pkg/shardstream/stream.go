// Package shardstream is the dial-out call stream between a shard and the control plane.
// The shard opens it. The control plane sends a function name and a payload, and the shard
// returns the result. Workflow definitions and step state stay on the control plane.
package shardstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sync"
	"time"

	"github.com/google/uuid"
)

// keepaliveInterval is shorter than the public gateway's 60s stream idle timeout,
// which closes a request that sends or receives nothing. A ping is not a call.
const keepaliveInterval = 20 * time.Second

// readIdleTimeout closes a half-open stream when no frame arrives. Both sides
// ping every keepaliveInterval, so a live peer always resets this.
const readIdleTimeout = 3 * keepaliveInterval

// Path is the full gRPC method used for shard connections.
const Path = ShardStream_Connect_FullMethodName

// OperatorLabel is the worker label of the control plane process that owns shard task state.
// A run with this label required is never assigned to a shard worker.
const OperatorLabel = "control_plane_operator"

// MetadataShardID is the run metadata key carrying the shard the operator must call.
const MetadataShardID = "shard_id"

const maxMessageBytes = 16 << 20

// Handler runs one function on the shard. payload is the raw JSON argument.
//
// Each connection runs one call at a time. The shard skips queued calls
// whose deadline has passed, but does not interrupt a running handler.
// Cancelling the caller's context drops that call on the control plane and
// does not stop the handler, so a retry can run the same function again.
// Handlers have to be idempotent. A running handler blocks later calls on
// that stream until it returns.
type Handler func(ctx context.Context, function string, payload json.RawMessage) (json.RawMessage, error)

// JSONHandler adapts a typed function to a stream handler.
func JSONHandler[I any, O any](fn func(context.Context, I) (*O, error)) Handler {
	return func(ctx context.Context, _ string, payload json.RawMessage) (json.RawMessage, error) {
		var input I
		if len(payload) > 0 && string(payload) != "null" {
			if err := json.Unmarshal(payload, &input); err != nil {
				return nil, err
			}
		}
		output, err := fn(ctx, input)
		if err != nil {
			return nil, err
		}
		if output == nil {
			return json.RawMessage(`{}`), nil
		}
		return json.Marshal(output)
	}
}

// Caller is the control-plane end of one shard connection.
type Caller struct {
	outbound chan *Invocation
	mu       sync.Mutex
	pending  map[string]chan *Result
	closed   chan struct{}
}

// Dial serves calls on a single gRPC stream. Stored endpoints may still
// contain an old URL path; gRPC always uses the generated Connect method.
func Dial(ctx context.Context, rawURL, token string, handler Handler) error {
	endpoint, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("shard stream: url: %w", err)
	}
	if endpoint.Scheme != "https" && (endpoint.Scheme != "http" || !isLoopback(endpoint.Hostname())) {
		return fmt.Errorf("shard stream: refusing to send the credential to %s", endpoint.Scheme)
	}
	return dialGRPC(ctx, endpoint, token, handler)
}

// streamAcceptedError is an error from a stream the control plane already accepted.
// The dialer retries that immediately. A refusal before acceptance keeps backing off.
type streamAcceptedError struct {
	err error
}

func (e *streamAcceptedError) Error() string { return e.err.Error() }

func (e *streamAcceptedError) Unwrap() error { return e.err }

func accepted(err error) error {
	if err == nil {
		return nil
	}
	return &streamAcceptedError{err: err}
}

// Accepted reports whether the control plane accepted the stream before err ended it.
// The dialer uses this to retry a dropped stream immediately. A dial that never
// connected, including a refused credential, returns false.
func Accepted(err error) bool {
	var accepted *streamAcceptedError
	return errors.As(err, &accepted)
}

// UnconfirmedError means a write may have committed, either because the
// handler lost its commit acknowledgement or because the stream dropped.
type UnconfirmedError struct{ Err error }

func (e *UnconfirmedError) Error() string { return "shard outcome unknown: " + e.Err.Error() }
func (e *UnconfirmedError) Unwrap() error { return e.Err }

// Call sends one function call to the shard and waits for its result.
func (c *Caller) Call(ctx context.Context, function string, payload json.RawMessage) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	id := uuid.NewString()
	call := &Invocation{Id: id, Function: function, Payload: payload}
	if deadline, ok := ctx.Deadline(); ok {
		ns := deadline.UnixNano()
		call.DeadlineUnixNano = &ns
	}
	done := make(chan *Result, 1)
	c.mu.Lock()
	if c.pending == nil {
		c.mu.Unlock()
		return nil, errors.New("shard stream is closed")
	}
	c.pending[id] = done
	c.mu.Unlock()

	select {
	case c.outbound <- call:
	case <-ctx.Done():
		c.drop(id)
		return nil, ctx.Err()
	case <-c.closed:
		return nil, errors.New("shard stream closed")
	}

	select {
	case <-ctx.Done():
		c.drop(id)
		return nil, &UnconfirmedError{ctx.Err()}
	case <-c.closed:
		return nil, &UnconfirmedError{errors.New("shard stream closed")}
	case msg := <-done:
		if msg.Unconfirmed {
			return nil, &UnconfirmedError{errors.New(msg.Error)}
		}
		if msg.Error != "" {
			return nil, errors.New(msg.Error)
		}
		if len(msg.Payload) == 0 {
			return json.RawMessage(`{}`), nil
		}
		return msg.Payload, nil
	}
}

// Close disconnects the stream and releases pending calls. It is safe to call more than once.
func (c *Caller) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending != nil {
		c.pending = nil
		close(c.closed)
	}
}

// Done is closed when the shard connection ends.
func (c *Caller) Done() <-chan struct{} {
	return c.closed
}

func (c *Caller) deliver(msg *Result) {
	c.mu.Lock()
	done := c.pending[msg.Id]
	delete(c.pending, msg.Id)
	c.mu.Unlock()
	if done != nil {
		done <- msg
	}
}

func (c *Caller) drop(id string) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
