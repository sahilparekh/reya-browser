package tools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

type fullParams struct {
	Action string `json:"action" jsonschema:"What to do" enum:"a,b,c"`
	N      int    `json:"n,omitempty" jsonschema:"A number"`
}

type partParams struct {
	Action string `json:"action,omitempty" jsonschema:"Default a" enum:"a"`
}

func servedSpec() *ToolSpec {
	return &ToolSpec{Name: "thing", Description: "Full description.", Params: fullParams{}, Planned: true,
		Served: partParams{}, ServedDescription: "Part description.", Handler: NotImplemented,
		Examples: []Example{{CLI: "thing a", Args: `{"action":"a"}`}}}
}

// A planned tool with a built part keeps its full schema in the catalog and is served, once a
// handler is bound, on the smaller one.
func TestServedPart(t *testing.T) {
	r := NewRegistry()
	sp := servedSpec()
	if err := r.Register(sp); err != nil {
		t.Fatal(err)
	}
	if !sp.Planned || !sp.Servable() || !slices.Equal(sp.Actions(), []string{"a", "b", "c"}) {
		t.Fatalf("catalog spec: planned %v actions %v", sp.Planned, sp.Actions())
	}
	unbound, err := r.Bind(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(unbound.Listed()) != 0 {
		t.Fatal("a planned tool without a handler is listed")
	}
	called := false
	b, err := r.Bind(map[string]Handler{"thing": func(context.Context, *Call) (*Result, error) {
		called = true
		return &Result{OK: true}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := b.Lookup("thing")
	if !ok || got.Planned || got.Description != "Part description." || !slices.Equal(got.Actions(), []string{"a"}) || len(b.Listed()) != 1 {
		t.Fatalf("served spec %+v", got)
	}
	if _, has := got.Schema().Properties["n"]; has {
		t.Fatal("the served schema has the full params")
	}
	// A call valid for the whole tool but outside the built part is not implemented; one valid for
	// neither is invalid.
	if err := got.Validate(json.RawMessage(`{"action":"b","n":2}`)); action.CodeOf(err) != CodeNotImplemented || !strings.Contains(err.Error(), "thing b") {
		t.Fatalf("unbuilt action: %v", err)
	}
	if err := got.Validate(json.RawMessage(`{"action":"z"}`)); action.CodeOf(err) != CodeInvalidParams {
		t.Fatalf("invalid action: %v", err)
	}
	// Binding the served registry again (as transports do to wrap handlers) keeps both answers.
	again, err := b.Bind(map[string]Handler{"thing": NotImplemented})
	if err != nil {
		t.Fatal(err)
	}
	g2, _ := again.Lookup("thing")
	if err := g2.Validate(json.RawMessage(`{"action":"b"}`)); action.CodeOf(err) != CodeNotImplemented {
		t.Fatalf("rebound, unbuilt action: %v", err)
	}
	if err := g2.Validate(json.RawMessage(`{"action":"a"}`)); err != nil {
		t.Fatalf("rebound, built action: %v", err)
	}
	if r := b.Invoke(context.Background(), &Call{Tool: "thing", Args: json.RawMessage(`{"action":"a"}`)}); !r.OK || !called {
		t.Fatalf("invoke: %+v", r)
	}
	// The catalog is not changed by binding.
	if sp.Description != "Full description." || !sp.Planned {
		t.Fatal("Bind changed the catalog spec")
	}
}

func TestServedPartRules(t *testing.T) {
	for name, mut := range map[string]func(*ToolSpec){
		"not planned":      func(s *ToolSpec) { s.Planned = false },
		"long description": func(s *ToolSpec) { s.ServedDescription = strings.Repeat("x", MaxDescriptionLen+1) },
		"undescribed": func(s *ToolSpec) {
			s.Served = struct {
				X string `json:"x"`
			}{}
		},
		"action outside the enum": func(s *ToolSpec) {
			s.Served = struct {
				Action string `json:"action" jsonschema:"x" enum:"z"`
			}{}
		},
	} {
		sp := servedSpec()
		mut(sp)
		if err := NewRegistry().Register(sp); err == nil {
			t.Errorf("%s: registered", name)
		}
	}
}
