package curate

import (
	"fmt"
	"sort"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/triage"
)

// A model declines a whole call for what is often one or two lines in it. The same input is declined again (the hub
// says so), so a refused batch is not resent as it is: it is split in two halves, in line order, and each half is
// tried on its own, down to minRefusedBatch lines or maxRefusalDepth splits. Only a batch that is still refused at
// that size is skipped. Every refused batch is kept on the run with the hub's reason and what became of it, for the
// report and the health page.
const (
	minRefusedBatch = 4
	maxRefusalDepth = 3 // a unit ends up in at most 8 batches: at most 15 calls for one unit
)

// inBatches calls call with d's lines, and with smaller batches of them when the model declines. part names the
// batch ("" for all of d's lines; "12-40" for lines 12 to 40) so that the batches' results do not overwrite each
// other. The error is call's other errors (the model unavailable, the context ended); a refusal is not one.
func (c *Curator) inBatches(step string, u *Unit, d triage.Decision, run *store.Run, call func(d triage.Decision, part string) error) error {
	return c.batch(step, u, d, "", 0, run, call)
}

func (c *Curator) batch(step string, u *Unit, d triage.Decision, part string, depth int, run *store.Run, call func(triage.Decision, string) error) error {
	lines := shownLines(d)
	maxDepth := maxRefusalDepth - depth
	if maxDepth <= 0 {
		maxDepth = -1
	}
	first := true
	refusedInTree := 0
	unreadableInTree := 0
	calls, err := model.SplitOn(lines, model.SplitPolicy{MinBatch: minRefusedBatch, MaxDepth: maxDepth}, func(ns []int) error {
		pd := d
		p := part
		if first {
			first = false
		} else {
			pd.Shown = make(map[int]bool, len(ns))
			for _, n := range ns {
				pd.Shown[n] = true
			}
			p = fmt.Sprintf("%d-%d", ns[0], ns[len(ns)-1])
		}
		return call(pd, p)
	}, func(ns []int, cause string, outcome model.SplitOutcome, ferr error) {
		r := c.batchFailure(step, u, ns, cause, ferr)
		if cause == model.SplitCauseUnreadable {
			unreadableInTree++
		} else {
			refusedInTree++
			run.Counts[step+"_refused"]++
		}
		if outcome == model.SplitOutcomeSkipped {
			r.Outcome = store.RefusalSkipped
			run.Refusals = append(run.Refusals, r)
			if cause != model.SplitCauseUnreadable {
				run.Counts[step+"_refused_skipped"]++
				run.Counts[step+"_refused_lines"] += len(ns)
			}
			c.logf("%s %s %s lines %d-%d %s, skipped: %s", step, u.Ref, u.Day, r.From, r.To, cause, r.Reason)
			return
		}
		r.Outcome = store.RefusalSplit
		run.Refusals = append(run.Refusals, r)
	})
	if refusedInTree > 0 || unreadableInTree > 0 {
		run.Counts[step+"_split_calls"] += calls
		c.logf("%s %s %s split tree: calls=%d refused=%d unreadable=%d", step, u.Ref, u.Day, calls, refusedInTree, unreadableInTree)
	}
	return err
}

func (c *Curator) batchFailure(step string, u *Unit, lines []int, cause string, err error) store.Refusal {
	r := store.Refusal{Step: step, Unit: u.Ref, Name: u.Meta.Name, Day: u.Day, Lines: len(lines), Reason: model.SplitReason(cause, err)}
	if cause == model.SplitCauseUnreadable {
		r.Cause = store.RefusalCauseUnreadable
	}
	if len(lines) > 0 {
		r.From, r.To = lines[0], lines[len(lines)-1]
	}
	return r
}

func countDailySkipped(refusals []store.Refusal) int {
	n := 0
	for _, r := range refusals {
		if r.Step == "daily" && r.Outcome == store.RefusalSkipped {
			n++
		}
	}
	return n
}

func countRefusalsOnly(refusals []store.Refusal) int {
	n := 0
	for _, r := range refusals {
		if !r.IsUnreadable() {
			n++
		}
	}
	return n
}

// shownLines are the line numbers of d's batch, in order.
func shownLines(d triage.Decision) []int {
	var out []int
	for n, ok := range d.Shown {
		if ok {
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out
}

// RefusalOutcome is the outcome in words, for the report and the health page.
func RefusalOutcome(o string) string {
	switch o {
	case store.RefusalSplit:
		return "拆小重试"
	case store.RefusalSkipped:
		return "跳过（这几行没读）"
	case store.RefusalWeekly:
		return "只进周级"
	}
	return o
}

var stepLabel = map[string]string{"triage": "分拣", "daily": "摘要", "memory": "记忆", "signals_correct": "纠正判定"}

// StepLabel is a step's name in words.
func StepLabel(s string) string {
	if l := stepLabel[s]; l != "" {
		return l
	}
	return s
}

func lineNumbers(ls []norm.Line) []int {
	out := make([]int, len(ls))
	for i, l := range ls {
		out[i] = l.N
	}
	return out
}
