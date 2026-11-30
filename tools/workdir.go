package tools

import (
	"context"

	"github.com/tk103331/oni3/internal/workdir"
)

// WithWorkingDir attaches a session working directory to a tool context.
func WithWorkingDir(ctx context.Context, dir string) context.Context {
	return workdir.With(ctx, dir)
}

// WorkingDir returns the session working directory attached to ctx, if any.
func WorkingDir(ctx context.Context) string {
	return workdir.From(ctx)
}
