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
func retireAfter(maxAge time.Duration) func(context.Context, net.Conn) context.Context {
	return func(ctx context.Context, _ net.Conn) context.Context {
		age := maxAge

		if jitter := maxAge / 5; jitter > 0 {
			age += rand.N(jitter) // #nosec G404 -- jitter, not security
		}

		return context.WithValue(ctx, retireAtKey{}, time.Now().Add(age))
	}
}

// retireAgedConnections answers the first unary call on a connection past its retirement time
// with Connection: close. On HTTP/2, net/http turns that into a single GOAWAY(NO_ERROR): the
// client opens a new connection for new calls while the calls already open finish on this one,
// which closes once they have. On HTTP/1.1 the connection closes after the response.
//
// Streams never trigger it. Some clients (@grpc/grpc-js) reset the other streams on a connection
// on the next keepalive ping after a GOAWAY, so a connection that carries only streams, such as a
// worker's listener, is not retired.
func (routes grpcRoutes) retireAgedConnections(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if retireAt, ok := r.Context().Value(retireAtKey{}).(time.Time); ok && time.Now().After(retireAt) && routes.streamType(r.URL.Path) == connect.StreamTypeUnary {
			w.Header().Set("Connection", "close")
		}

		next.ServeHTTP(w, r)
	})
}
