package routing

import "context"

type v2Key struct{}

func WithV2(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, v2Key{}, enabled)
}

// IsV2 reports whether the v2 engine serves the call. It panics if WithV2 was not called.
func IsV2(ctx context.Context) bool {
	return ctx.Value(v2Key{}).(bool)
}
