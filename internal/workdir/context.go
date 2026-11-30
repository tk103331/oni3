package workdir

import "context"

type contextKey struct{}

// With adds a working directory to ctx for tools that execute in a session.
func With(ctx context.Context, dir string) context.Context {
	if dir == "" {
		return ctx
	}
	return context.WithValue(ctx, contextKey{}, dir)
}

// From returns the working directory stored in ctx, if any.
func From(ctx context.Context) string {
	dir, _ := ctx.Value(contextKey{}).(string)
	return dir
}
