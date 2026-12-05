package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// A tool that runs other tools (a replay run) gets the dispatcher through its context: the
// nested calls carry the same caller and meet the same tool filter.
func TestDispatcherNestedCalls(t *testing.T) {
	r := fakeRegistry(t)
	r.MustRegister(&tools.ToolSpec{Name: "runner", Title: "Runner", Description: "Run whoami, then slow.", Params: echoParams{},
		Handler: func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
			d := tools.DispatchOf(ctx)
			if d == nil {
				return &tools.Result{OK: true, Text: "no dispatcher"}, nil
			}
			first := d(ctx, "whoami", json.RawMessage(`{}`))
			second := d(ctx, "slow", json.RawMessage(`{"ms":1}`))
			code := ""
			if second.Error != nil {
				code = string(second.Error.Code)
			}
			return &tools.Result{OK: true, Text: first.Text + "|" + code}, nil
		}})
	d, err := NewDispatcher(r, "runner,whoami", "", func(ctx context.Context, c session.Caller) context.Context {
		return context.WithValue(ctx, callerKey{}, c)
	})
	if err != nil {
		t.Fatal(err)
	}
	res := d.Dispatch(context.Background(), session.Caller{Owner: "agent-7"}, "runner", nil, nil)
	if res.IsError() || res.Text != "owner=agent-7 ctx=agent-7|"+string(tools.CodeToolDisabled) {
		t.Fatalf("nested calls: %+v %q", res.Error, res.Text)
	}
}
