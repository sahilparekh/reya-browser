package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// A result with an image gets an image content block after its text; the structured copy does
// not repeat it, and a failed result shows no image.
func TestImageContentBlock(t *testing.T) {
	r := tools.NewRegistry()
	fail := false
	r.MustRegister(&tools.ToolSpec{Name: "pic", Title: "Picture", Description: "Return a picture.", Params: echoParams{},
		Annotations: tools.Annotations{ReadOnly: true},
		Handler: func(context.Context, *tools.Call) (*tools.Result, error) {
			res := &tools.Result{OK: !fail, Data: map[string]any{"width": 2}, Image: &tools.Image{MIME: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}}}
			if fail {
				res.Error = tools.ErrorResult(context.Canceled).Error
			}
			return res, nil
		}})
	srv, err := New(Options{Registry: r, Structured: true})
	if err != nil {
		t.Fatal(err)
	}
	c := &conn{s: srv}
	out := c.run(context.Background(), session.Caller{Owner: "t"}, "pic", nil, nil)
	b, _ := json.Marshal(out)
	s := string(b)
	if len(out.Content) != 2 || !strings.Contains(s, `{"type":"image","data":"iVBORw==","mimeType":"image/png"}`) {
		t.Fatalf("content: %s", s)
	}
	if strings.Count(s, "iVBORw==") != 1 {
		t.Errorf("the image is repeated: %s", s)
	}
	fail = true
	if out := c.run(context.Background(), session.Caller{Owner: "t"}, "pic", nil, nil); len(out.Content) != 1 || !out.IsError {
		t.Errorf("a failed call carries an image: %+v", out)
	}
}
