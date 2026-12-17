// Package shardstream is the dial-out call stream between a shard and the control plane.
// The shard opens it. The control plane sends a function name and a payload, and the shard
// returns the result. Workflow definitions and step state stay on the control plane.
package shardstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/google/uuid"
)

// keepaliveInterval is shorter than the public gateway's 60s stream idle timeout,
// which closes a request that sends or receives nothing. A ping is not a call.
const keepaliveInterval = 20 * time.Second

// readIdleTimeout closes a half-open stream when no line arrives. Both sides
// ping every keepaliveInterval, so a live peer always resets this.
const readIdleTimeout = 3 * keepaliveInterval

// Path is the control-plane route a shard dials.
const Path = "/api/v1/control-plane/shard-stream"

// OperatorLabel is the worker label of the control plane process that owns shard task state.
// A run with this label required is never assigned to a shard worker.
const OperatorLabel = "control_plane_operator"

// MetadataShardID is the run metadata key carrying the shard the operator must call.
const MetadataShardID = "shard_id"

const maxMessageBytes = 16 << 20

// Handler runs one function on the shard. payload is the raw JSON argument.
//
// Delivery is at-least-once, and one connection runs calls one at a time.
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

type message struct {
	Kind     string          `json:"kind"`
	ID       string          `json:"id"`
	Function string          `json:"function,omitempty"`
	Payload  json.RawMessage `json:"payload,omitempty"`
	Error    string          `json:"error,omitempty"`
}

// Caller is the control-plane end of one shard connection.
type Caller struct {
	outbound       chan *Invocation
	w              io.Writer
	flush          func()
	mu             sync.Mutex
	pending        map[string]chan message
	closed         chan struct{}
	closeTransport func()
	errOnce        sync.Once
	err            error
}

// Accept reads the shard's response stream and returns a caller. The handler returns
// after the connection closes.
func Accept(w http.ResponseWriter, r *http.Request) (*Caller, error) {
	// The shard writes results on the request body while this response carries calls.
	// Without full duplex the server drains the body before the first write and both sides wait.
	controller := http.NewResponseController(w)
	if err := controller.EnableFullDuplex(); err != nil {
		return nil, err
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, errors.New("shard stream requires a flushing response")
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	caller := newCaller(w, flusher.Flush)
	caller.closeTransport = func() {
		// Interrupt blocked reads and writes before closing the body or taking caller.mu.
		now := time.Now()
		_ = controller.SetReadDeadline(now)
		_ = controller.SetWriteDeadline(now)
		_ = r.Body.Close()
	}
	go caller.read(r.Body, func() {
		_ = controller.SetReadDeadline(time.Now().Add(readIdleTimeout))
	})
	go caller.keepalive()
	return caller, nil
}

// Dial dials the control plane and serves calls until the connection or ctx ends.
func Dial(ctx context.Context, rawURL, token string, handler Handler, client *http.Client) error {
	if err := validateStreamURL(rawURL); err != nil {
		return err
	}
	if endpoint, err := url.Parse(rawURL); err == nil && endpoint.Path == GRPCPath {
		return dialGRPC(ctx, endpoint, token, handler)
	}
	client = streamClient(client)
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, reader)
	if err != nil {
		return err
	}
	// The pipe must unblock even when cancellation happens inside client.Do.
	// Closing the write side hands the cancellation to the transport's body read,
	// so the caller sees the context error whichever of the two the transport notices first.
	stop := context.AfterFunc(ctx, func() {
		_ = writer.CloseWithError(ctx.Err())
	})
	defer stop()
	// This connection belongs to one stream. Closing it after a rejection also
	// lets the server reply without draining an otherwise unbounded request body.
	req.Close = true
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-ndjson")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("shard stream: http %d: %s", resp.StatusCode, bytes.TrimSpace(body))
	}

	var writeMu sync.Mutex
	pingCtx, pingCancel := context.WithCancel(ctx)
	defer pingCancel()
	go writeKeepalive(pingCtx, &writeMu, writer)

	scanner := newScanner(resp.Body)
	for scanner.Scan() {
		var msg message
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			return accepted(fmt.Errorf("shard stream: decode call: %w", err))
		}
		if msg.Kind != "call" {
			continue
		}
		payload, callErr := handler(ctx, msg.Function, msg.Payload)
		reply := message{Kind: "result", ID: msg.ID, Payload: payload}
		if callErr != nil {
			reply.Error = callErr.Error()
			reply.Payload = nil
		}
		encoded, err := json.Marshal(reply)
		if err != nil {
			return accepted(err)
		}
		writeMu.Lock()
		_, err = writer.Write(append(encoded, '\n'))
		writeMu.Unlock()
		if err != nil {
			return accepted(err)
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return accepted(err)
	}
	return accepted(writer.Close())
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

// Call sends one function call to the shard and waits for its result.
func (c *Caller) Call(ctx context.Context, function string, payload json.RawMessage) (json.RawMessage, error) {
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	id := uuid.NewString()
	done := make(chan message, 1)
	c.mu.Lock()
	if c.pending == nil {
		c.mu.Unlock()
		return nil, errors.New("shard stream is closed")
	}
	c.pending[id] = done
	c.mu.Unlock()

	if c.outbound != nil {
		select {
		case c.outbound <- &Invocation{Id: id, Function: function, Payload: payload}:
		case <-ctx.Done():
			c.drop(id)
			return nil, ctx.Err()
		case <-c.closed:
			return nil, errors.New("shard stream closed")
		}
	} else if err := c.writeMessage(message{Kind: "call", ID: id, Function: function, Payload: payload}); err != nil {
		c.fail(err)
		return nil, err
	}

	select {
	case <-ctx.Done():
		c.drop(id)
		return nil, ctx.Err()
	case <-c.closed:
		return nil, errors.New("shard stream closed")
	case msg := <-done:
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
	c.fail(errors.New("shard stream closed"))
}

// Done is closed when the shard connection ends.
func (c *Caller) Done() <-chan struct{} {
	return c.closed
}

func newCaller(w io.Writer, flush func()) *Caller {
	return &Caller{
		w:       w,
		flush:   flush,
		pending: map[string]chan message{},
		closed:  make(chan struct{}),
	}
}

func (c *Caller) read(r io.Reader, extend func()) {
	scanner := newScanner(r)
	for {
		if extend != nil {
			extend()
		}
		if !scanner.Scan() {
			break
		}
		var msg message
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			c.fail(err)
			return
		}
		if msg.Kind != "result" {
			continue
		}
		c.deliver(msg)
	}
	err := scanner.Err()
	if err == nil {
		err = io.EOF
	}
	c.fail(err)
}

func (c *Caller) deliver(msg message) {
	c.mu.Lock()
	done := c.pending[msg.ID]
	delete(c.pending, msg.ID)
	c.mu.Unlock()
	if done != nil {
		done <- msg
	}
}

func (c *Caller) keepalive() {
	ticker := time.NewTicker(keepaliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.closed:
			return
		case <-ticker.C:
			if err := c.writeMessage(message{Kind: "ping"}); err != nil {
				return
			}
		}
	}
}

func (c *Caller) writeMessage(msg message) error {
	encoded, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		return errors.New("shard stream is closed")
	}
	_, err = c.w.Write(append(encoded, '\n'))
	if err == nil && c.flush != nil {
		c.flush()
	}
	return err
}

func writeKeepalive(ctx context.Context, mu *sync.Mutex, w io.Writer) {
	ticker := time.NewTicker(keepaliveInterval)
	defer ticker.Stop()
	encoded, err := json.Marshal(message{Kind: "ping"})
	if err != nil {
		return
	}
	encoded = append(encoded, '\n')
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			mu.Lock()
			_, err := w.Write(encoded)
			mu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

func (c *Caller) drop(id string) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *Caller) fail(err error) {
	c.errOnce.Do(func() {
		if c.closeTransport != nil {
			c.closeTransport()
		}
		c.mu.Lock()
		c.err = err
		c.pending = nil
		close(c.closed)
		c.mu.Unlock()
	})
}

func validateStreamURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("shard stream: url: %w", err)
	}
	if parsed.Scheme == "https" {
		return nil
	}
	if parsed.Scheme == "http" && isLoopback(parsed.Hostname()) {
		return nil
	}
	return fmt.Errorf("shard stream: refusing to send the credential to %s", parsed.Scheme)
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// streamClient reads with a deadline so a peer that vanishes without a FIN
// is noticed without waiting for the gateway idle timeout.
func streamClient(base *http.Client) *http.Client {
	if base == nil {
		base = http.DefaultClient
	}
	var transport *http.Transport
	switch current := base.Transport.(type) {
	case nil:
		transport = http.DefaultTransport.(*http.Transport)
	case *http.Transport:
		transport = current
	default:
		return base
	}
	cloned := transport.Clone()
	dial := cloned.DialContext
	cloned.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		var conn net.Conn
		var err error
		if dial != nil {
			conn, err = dial(ctx, network, addr)
		} else {
			conn, err = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext(ctx, network, addr)
		}
		if err != nil {
			return nil, err
		}
		return &readDeadlineConn{Conn: conn, timeout: readIdleTimeout}, nil
	}
	return &http.Client{Transport: cloned, Timeout: base.Timeout}
}

type readDeadlineConn struct {
	net.Conn
	timeout time.Duration
}

func (c *readDeadlineConn) Read(p []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(c.timeout)); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

func newScanner(r io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxMessageBytes)
	return scanner
}
