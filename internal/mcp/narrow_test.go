package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

type batchStep struct {
	Tool string         `json:"tool" jsonschema:"Tool"`
	Args map[string]any `json:"args,omitempty" jsonschema:"Arguments"`
}

type batchArgs struct {
	Steps []batchStep `json:"steps" jsonschema:"Steps"`
}

// withBatch is the fake registry plus a batch tool that runs nothing.
func withBatch(t *testing.T) *tools.Registry {
	r := fakeRegistry(t)
	r.MustRegister(&tools.ToolSpec{Name: "batch", Title: "Batch", Description: "Run steps.", Params: batchArgs{},
		Handler: func(_ context.Context, c *tools.Call) (*tools.Result, error) {
			return &tools.Result{OK: true, Text: "ran"}, nil
		}})
	return r
}

// A narrowed dispatcher offers the intersection of its lists, refuses the rest by name and inside
// a batch, and leaves the dispatcher it came from as it was.
func TestNarrowAndBatchSteps(t *testing.T) {
	d, err := NewDispatcher(withBatch(t), "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if d.Narrow(nil) != d {
		t.Fatal("an empty list narrowed the dispatcher")
	}
	n := d.Narrow([]string{"echo", "batch", "missing"})
	ctx, c := context.Background(), session.Caller{Owner: "t"}
	if r := n.Dispatch(ctx, c, "whoami", nil, nil); r.Error == nil || r.Error.Code != tools.CodeToolDisabled {
		t.Fatalf("narrowed out: %+v", r)
	} else if !strings.Contains(r.Error.Message, "API key") {
		t.Fatalf("a tool the key leaves out is reported as turned off in the server: %q", r.Error.Message)
	}
	if r := d.Dispatch(ctx, c, "whoami", nil, nil); r.IsError() {
		t.Fatalf("the original changed: %+v", r.Error)
	}
	if ts := n.Tools(); len(ts) != 2 {
		t.Fatalf("tools: %v", ts)
	}
	steps := func(tool string) json.RawMessage {
		return json.RawMessage(`{"steps":[{"tool":"echo"},{"tool":"` + tool + `","args":{}}]}`)
	}
	if r := n.Dispatch(ctx, c, "batch", steps("whoami"), nil); r.Error == nil || r.Error.Code != tools.CodeToolDisabled {
		t.Fatalf("batch step of a narrowed-out tool: %+v", r)
	}
	if r := n.Dispatch(ctx, c, "batch", json.RawMessage(`{"STEPS":[{"TOOL":"whoami"}]}`), nil); r.Error == nil {
		t.Fatal("batch step spelled in capitals")
	}
	if r := n.Dispatch(ctx, c, "batch", steps("echo"), nil); r.IsError() {
		t.Fatalf("allowed batch: %+v", r.Error)
	}
	// A narrower list of a narrowed dispatcher cannot widen it.
	if r := n.Narrow([]string{"whoami"}).Dispatch(ctx, c, "whoami", nil, nil); r.Error == nil {
		t.Fatal("narrowing widened")
	}
	// The service's own filter applies to batch steps as well (it did not before).
	f, _ := NewDispatcher(withBatch(t), "echo,batch", "", nil)
	if r := f.Dispatch(ctx, c, "batch", steps("whoami"), nil); r.Error == nil || r.Error.Code != tools.CodeToolDisabled {
		t.Fatalf("filtered batch step: %+v", r)
	} else if strings.Contains(r.Error.Message, "API key") {
		t.Fatalf("a tool the server turned off is blamed on a key: %q", r.Error.Message)
	}
}

// A guard sees every call and every batch step, with its arguments.
func TestGuard(t *testing.T) {
	d, _ := NewDispatcher(withBatch(t), "", "", nil)
	var seen []string
	g := d.WithGuard(func(tool string, args json.RawMessage) *tools.Result {
		seen = append(seen, tool+string(args))
		if tool == "whoami" {
			return tools.ErrorResult(action.New("NOPE", "no", ""))
		}
		return nil
	})
	ctx, c := context.Background(), session.Caller{Owner: "t"}
	if r := g.Dispatch(ctx, c, "whoami", nil, nil); r.Error == nil || r.Error.Code != "NOPE" {
		t.Fatalf("guarded: %+v", r)
	}
	if r := g.Dispatch(ctx, c, "batch", json.RawMessage(`{"steps":[{"tool":"echo","args":{"text":"x"}},{"tool":"whoami"}]}`), nil); r.Error == nil || r.Error.Code != "NOPE" {
		t.Fatalf("guarded batch step: %+v", r)
	}
	if r := g.Dispatch(ctx, c, "echo", json.RawMessage(`{"text":"y"}`), nil); r.IsError() {
		t.Fatalf("echo: %+v", r.Error)
	}
	want := []string{"whoami{}", `echo{"text":"x"}`, "whoami{}", `echo{"text":"y"}`}
	if len(seen) != len(want) {
		t.Fatalf("seen %q", seen)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("seen %q", seen)
		}
	}
}
