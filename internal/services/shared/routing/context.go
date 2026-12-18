package routing

import "context"

type v2Key struct{}

func WithV2(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, v2Key{}, enabled)
}

// IsV2 reads the engine choice set by gRPC authentication, or by the in-process operator host
// for calls that bypass it. A context without it is a programming error, so this panics.
func IsV2(ctx context.Context) bool {
	return ctx.Value(v2Key{}).(bool)
}
