package shardstream

//go:generate protoc --go_out=paths=source_relative:. --go-grpc_out=paths=source_relative:. stream.proto

import (
	"context"
	"crypto/tls"
	"errors"
	"net/url"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// GRPCPath selects gRPC without changing previously persisted HTTP endpoints.
const GRPCPath = ShardStream_Connect_FullMethodName

// NewGRPCServer applies the same message budget as the HTTP transport.
func NewGRPCServer(service ShardStreamServer) *grpc.Server {
	s := grpc.NewServer(grpc.MaxRecvMsgSize(maxMessageBytes), grpc.MaxSendMsgSize(maxMessageBytes))
	RegisterShardStreamServer(s, service)
	return s
}

// AcceptGRPC starts an authenticated stream. The RPC must return when Done
// closes, so gRPC can interrupt any blocked Send or Recv.
func AcceptGRPC(stream ShardStream_ConnectServer) (*Caller, error) {
	if err := stream.Send(&Invocation{}); err != nil {
		return nil, err
	}
	c := newCaller(nil, nil)
	c.outbound = make(chan *Invocation)
	go func() {
		defer c.Close()
		idle := time.AfterFunc(readIdleTimeout, c.Close)
		defer idle.Stop()
		for {
			result, err := stream.Recv()
			if err != nil {
				return
			}
			idle.Reset(readIdleTimeout)
			if result.Id != "" {
				c.deliver(message{ID: result.Id, Payload: result.Payload, Error: result.Error})
			}
		}
	}()
	go func() {
		defer c.Close()
		_ = sendFrames(stream.Context(), c.Done(), c.outbound, stream.Send)
	}()
	return c, nil
}

// HTTP/2 PINGs terminate at Envoy and don't reset its per-stream idle timer.
// One sender owns each direction, including empty application heartbeats.
func sendFrames[T any](ctx context.Context, done <-chan struct{}, messages <-chan *T, send func(*T) error) error {
	ticker := time.NewTicker(keepaliveInterval)
	defer ticker.Stop()
	for {
		var frame *T
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return nil
		case <-ticker.C:
			frame = new(T)
		case frame = <-messages:
		}
		if err := send(frame); err != nil {
			return err
		}
	}
}

func dialGRPC(parent context.Context, endpoint *url.URL, token string, handler Handler) error {
	if endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return errors.New("invalid shard gRPC endpoint")
	}
	creds := credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	if endpoint.Scheme == "http" && isLoopback(endpoint.Hostname()) {
		creds = insecure.NewCredentials()
	}
	conn, err := grpc.NewClient("dns:///"+endpoint.Host, grpc.WithTransportCredentials(creds),
		grpc.WithDisableRetry(), grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxMessageBytes), grpc.MaxCallSendMsgSize(maxMessageBytes)))
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	idle := time.AfterFunc(readIdleTimeout, cancel)
	defer idle.Stop()
	stream, err := NewShardStreamClient(conn).Connect(metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+token)))
	if err != nil {
		return err
	}
	// The initial empty invocation distinguishes rejection from a dropped link.
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	if first.Id != "" {
		return errors.New("missing shard stream acknowledgement")
	}
	results := make(chan *Result)
	go func() {
		defer cancel()
		_ = sendFrames(ctx, nil, results, stream.Send)
	}()
	for {
		idle.Reset(readIdleTimeout)
		call, err := stream.Recv()
		idle.Stop()
		if err != nil {
			return accepted(err)
		}
		if call.Id == "" {
			continue
		}
		payload, err := handler(ctx, call.Function, call.Payload)
		result := &Result{Id: call.Id, Payload: payload}
		if err != nil {
			result.Error, result.Payload = err.Error(), nil
		}
		select {
		case results <- result:
		case <-ctx.Done():
			return accepted(ctx.Err())
		}
	}
}
