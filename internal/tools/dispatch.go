package tools

import (
	"context"
	"encoding/json"
)

// DispatchFunc runs one tool call the way the transport that carried the current call runs
// calls: with the same caller, the same tool filter and the same rules.
type DispatchFunc func(ctx context.Context, tool string, args json.RawMessage) *Result

type dispatchKey struct{}

// WithDispatch returns a context that carries the transport's dispatch, so a tool that runs other
// tools (a replay script) runs them exactly as if the caller had sent them one at a time.
func WithDispatch(ctx context.Context, f DispatchFunc) context.Context {
	return context.WithValue(ctx, dispatchKey{}, f)
}

// DispatchOf returns the dispatch the context carries, or nil.
func DispatchOf(ctx context.Context) DispatchFunc {
	f, _ := ctx.Value(dispatchKey{}).(DispatchFunc)
	return f
}
