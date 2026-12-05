package page

import (
	"context"
	"fmt"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Step is one action of a batch. Run calls one of the Page's actions with
// the context it is given (for example
// func(ctx) *action.Result { return p.Click(ctx, opts) }).
type Step struct {
	Tool string
	Run  func(ctx context.Context) *action.Result
}

// BatchOptions are the parameters of Batch.
type BatchOptions struct {
	Common
	Steps []Step
}

// MaxBatchSteps bounds a batch.
const MaxBatchSteps = 50

// Batch runs steps in order on this tab, holding the tab for the whole
// batch. Steps settle briefly and do not observe; the batch observes once
// at the end. The first failing step stops the batch with BATCH_ABORTED,
// and the result lists every step that ran.
func (p *Page) Batch(ctx context.Context, o BatchOptions) *action.Result {
	if _, nested := inBatch(ctx); nested {
		return p.finish(action.Fail("batch", action.InvalidArgs("batch", "steps", "contains a batch",
			"list the inner steps directly in one batch")), nowTime())
	}
	if len(o.Steps) == 0 {
		return p.finish(action.Fail("batch", action.InvalidArgs("batch", "steps", "is empty", "1 to 50 steps")), nowTime())
	}
	if len(o.Steps) > MaxBatchSteps {
		return p.finish(action.Fail("batch", action.InvalidArgs("batch", "steps", fmt.Sprintf("has %d steps", len(o.Steps)),
			"at most 50 steps; split the work")), nowTime())
	}
	return p.job(ctx, "batch", o.Common, func(ctx context.Context, r *action.Result) error {
		var steps []map[string]any
		defer func() { r.Set("steps", steps) }()
		for i, st := range o.Steps {
			if st.Run == nil {
				return action.BatchAborted(i, st.Tool, action.InvalidArgs("batch", "steps", "has a step without an action", "a tool call"))
			}
			b := &batchState{final: i == len(o.Steps)-1}
			sr := st.Run(context.WithValue(ctx, batchKey{}, b))
			if sr == nil {
				sr = &action.Result{Tool: st.Tool, OK: true}
			}
			rec := map[string]any{"i": i, "tool": st.Tool, "ok": sr.OK}
			if len(sr.Data) > 0 {
				rec["data"] = sr.Data
			}
			if sr.Settle != nil {
				rec["settle"] = sr.Settle.Why
			}
			if sr.Error != nil {
				rec["error"] = string(sr.Error.Code)
			}
			steps = append(steps, rec)
			for _, n := range sr.Notices {
				data := map[string]any{"step": i}
				for k, v := range n.Data {
					data[k] = v
				}
				r.AddNotice(n.Type, n.Text, data)
			}
			r.Changed = r.Changed || sr.Changed
			if !sr.OK {
				return action.BatchAborted(i, st.Tool, sr.Error)
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		return nil
	})
}
