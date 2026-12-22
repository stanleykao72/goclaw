package agycli

import "context"

type beforeSendKey struct{}

// WithBeforeSend has f called once agy takes input, just before a message is
// typed. Until then, anything agy does belongs to an earlier turn.
func WithBeforeSend(ctx context.Context, f func()) context.Context {
	return context.WithValue(ctx, beforeSendKey{}, f)
}

// BeforeSend calls what WithBeforeSend set, if anything.
func BeforeSend(ctx context.Context) {
	if f, ok := ctx.Value(beforeSendKey{}).(func()); ok {
		f()
	}
}
