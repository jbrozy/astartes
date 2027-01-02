package query

import (
	"context"

	"github.com/astartes/astartes/internal/model"
)

// ShowOptions select what Show reports about a target.
type ShowOptions struct {
	View       string // "" picks the view that fits the target
	Depth      int
	Start, End int
	Budget     int // tokens for a symbol's context
}

// Show is the single entry point for looking at code: an overview of the
// repository, the outline of a file or directory, or the working context of a
// symbol, unless a view asks for one aspect.
func (e *Engine) Show(ctx context.Context, sess *Session, target string, o ShowOptions) string {
	view := o.View
	if view == "" && (o.Start > 0 || o.End > 0) {
		view = "source"
	}
	switch view {
	case "":
	case "outline":
		return e.Explore(target, o.Depth)
	case "source":
		if o.End > 0 {
			o.Start = max(o.Start, 1)
		}
		out := e.Source(target, o.Start, o.End, 0)
		if o.Start == 0 {
			e.sentSource(sess, target, out, o.Budget)
		}
		return out
	case "describe":
		return e.Describe(ctx, target, false)
	case "callers", "callees":
		return e.CallGraph(ctx, target, view, o.Depth)
	case "types":
		return e.TypeHierarchy(target, o.Depth)
	case "imports":
		return e.Dependencies(target)
	case "impact":
		return e.Impact(ctx, target, o.Depth)
	default:
		return "error: unknown view " + view + "; use outline, source, describe, callers, callees, types, imports or impact"
	}
	ns, err := e.resolve(target)
	if err != nil {
		return "error: " + err.Error()
	}
	if len(ns) == 1 && !ns[0].Kind.IsSymbol() {
		if ns[0].Kind == model.KindRepo {
			return e.Overview()
		}
		return e.Explore(ns[0].ID, o.Depth)
	}
	return e.Context(ctx, sess, target, o.Budget)
}

// sentSource remembers the body of a symbol sent by view=source, so that a
// context pack does not repeat it as a helper.
func (e *Engine) sentSource(sess *Session, target, out string, budget int) {
	n, _ := e.one(target)
	if n == nil || !n.Kind.IsCallable() || n.Lines() > maxHelper || budget > 0 && EstimateTokens(out) > budget {
		return
	}
	sess.markBody(bodyKey(n))
}
