package grpc

import (
	"context"
	"math/rand/v2"
	"net"
	"net/http"
	"time"

	"connectrpc.com/connect"
)

type retireAtKey struct{}

// retireAfter is an http.Server.ConnContext that gives each connection a retirement time maxAge
// from now, plus up to 20% jitter so that connections opened together do not retire together.
func retireAfter(maxAge time.Duration, now func() time.Time) func(context.Context, net.Conn) context.Context {
	return func(ctx context.Context, _ net.Conn) context.Context {
		age := maxAge

		if jitter := maxAge / 5; jitter > 0 {
			age += rand.N(jitter) // #nosec G404 -- jitter, not security
		}

		return context.WithValue(ctx, retireAtKey{}, now().Add(age))
	}
}

// retireAgedConnections sets Connection: close on the first unary call handled by a connection
// past its retirement time. On HTTP/2, net/http turns that into a single GOAWAY(NO_ERROR): the
// client opens a new connection for new calls while already-open streams finish on this one,
// which closes once they do. On HTTP/1.1 the connection closes after the response.
func (routes grpcRoutes) retireAgedConnections(next http.Handler, now func() time.Time) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only mounted unary calls trigger retirement, never streaming RPCs: some clients
		// (@grpc/grpc-js) reset sibling streams on the next keepalive ping after a GOAWAY,
		// so this spares stream-only connections (such as run-event listeners); connections
		// that mix streams with unary calls still retire on a unary call.
		if retireAt, ok := r.Context().Value(retireAtKey{}).(time.Time); ok && now().After(retireAt) {
			if st, mounted := routes.streamType(r.URL.Path); mounted && st == connect.StreamTypeUnary {
				w.Header().Set("Connection", "close")
			}
		}

		next.ServeHTTP(w, r)
	})
}
