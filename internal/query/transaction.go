package query

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/astartes/astartes/internal/txn"
)

// A refactoring is a transaction. Several steps run on a fork of the index,
// where the changed files exist in memory only, and the result is checked
// before anything is written. Files are then replaced all or none, and the
// last change can be undone.

// Step is one refactoring of several. Its target is named as it is after the
// steps before.
type Step struct {
	Target string
	RefactorOptions
}

func (s Step) String() string {
	out := s.Target
	if s.Rename != "" {
		out += " rename " + s.Rename
	}
	if s.Params != nil {
		out += " params (" + *s.Params + ")"
	}
	if s.Args != nil {
		out += " args (" + *s.Args + ")"
	}
	return out
}

// touched collects what the check of a refactoring has to look at.
type touched struct {
	params  map[string]bool // current names of targets whose parameters or arguments changed
	renamed map[string]bool // qualified names that are gone on purpose
}

func (t *touched) add(r *refactoring) {
	if t.params == nil {
		t.params, t.renamed = map[string]bool{}, map[string]bool{}
	}
	name := strings.TrimSuffix(r.name, "!")
	changed := t.params[name] || r.opt.Params != nil || r.opt.Args != nil
	if r.opt.Rename != "" {
		name = r.opt.Rename
		t.renamed[r.target.QualName] = true
	}
	if changed {
		t.params[name] = true
	}
}

func (e *Engine) log() *txn.Log { return txn.New(e.ix.Root(), e.ix.DBPath()+".refactor") }

// Recover rolls back a refactoring that was interrupted while it wrote its
// files. It returns a note about it, if there was one.
func (e *Engine) Recover(ctx context.Context) (note string, err error) {
	files, err := e.log().Recover()
	if len(files) > 0 {
		note = "note: rolled back an interrupted refactoring: " + capStr(files, 10) + "\n"
		if _, serr := e.ix.SyncPaths(ctx, files); err == nil {
			err = serr
		}
	}
	return note, err
}

// Refactor applies (or previews) a change to a symbol and all its uses.
func (e *Engine) Refactor(ctx context.Context, sess *Session, target string, o RefactorOptions) string {
	e.editing.Lock()
	defer e.editing.Unlock()
	note, err := e.Recover(ctx)
	if err != nil {
		return note + "error: " + err.Error() + "\n"
	}
	out, r, done := e.refactor(ctx, target, o)
	if !done {
		return note + out
	}
	var t touched
	t.add(r)
	return note + out + report(e.problems(ctx, sess, t))
}

// RefactorSteps does several refactorings as one: all or none. It changes
// nothing either if the result has problems, unless force is set.
func (e *Engine) RefactorSteps(ctx context.Context, sess *Session, steps []Step, dryRun, force bool) string {
	e.editing.Lock()
	defer e.editing.Unlock()
	note, err := e.Recover(ctx)
	if err != nil {
		return note + "error: " + err.Error() + "\n"
	}
	if len(steps) == 0 {
		return note + "error: no steps\n"
	}
	f, err := e.fork()
	if err != nil {
		return note + "error: nothing changed: " + err.Error() + "\n"
	}
	defer f.ix.Close()

	var b strings.Builder
	var t touched
	for i, s := range steps {
		head := fmt.Sprintf("step %d: %s\n", i+1, s)
		o := s.RefactorOptions
		o.DryRun = false
		out, r, done := f.refactor(ctx, s.Target, o)
		if !done {
			return note + fmt.Sprintf("nothing changed: step %d of %d cannot be done\n", i+1, len(steps)) + head + strings.TrimSuffix(out, "\n") + "\n"
		}
		b.WriteString(head + out)
		t.add(r)
	}
	bad := f.problems(ctx, nil, t)
	if err := ctx.Err(); err != nil {
		return note + "error: nothing changed: " + err.Error() + "\n"
	}
	var files []txn.File
	var paths []string
	now := f.ix.Overlay()
	for _, p := range slices.Sorted(maps.Keys(now)) {
		if !bytes.Equal(f.base[p], now[p]) {
			files = append(files, txn.File{Path: p, Old: f.base[p], New: now[p]})
			paths = append(paths, p)
		}
	}
	size := fmt.Sprintf("%d files in %d steps", len(files), len(steps))
	switch {
	case dryRun:
		return note + "preview, nothing changed: " + size + "\n" + b.String() + report(bad)
	case len(bad) > 0 && !force:
		return note + "nothing changed: the result would have problems. Add steps that solve them, or repeat the call with force.\n" + report(bad)
	case len(files) == 0:
		return note + "nothing changed: the steps cancel each other out\n"
	}
	label := steps[0].String()
	if len(steps) > 1 {
		label = fmt.Sprintf("%d steps, from %s to %s", len(steps), steps[0], steps[len(steps)-1])
	}
	_, before := e.ix.Changes(0)
	if err := e.log().Commit(label, files); err != nil {
		return note + failed(err)
	}
	// the result is checked already: the next verify need not do it again
	if _, err := e.ix.SyncPaths(ctx, paths); err != nil {
		note += fmt.Sprintf("warning: index not updated: %v\n", err)
	}
	if sess != nil {
		_, after := e.ix.Changes(0)
		sess.mu.Lock()
		if sess.verifySeq == before {
			sess.verifySeq = after
		}
		sess.mu.Unlock()
	}
	return note + "changed " + size + "\n" + b.String() + report(bad)
}

// Undo takes the last refactoring back.
func (e *Engine) Undo(ctx context.Context) string {
	e.editing.Lock()
	defer e.editing.Unlock()
	note, err := e.Recover(ctx)
	if err != nil {
		return note + "error: " + err.Error() + "\n"
	}
	label, files, err := e.log().Undo()
	if errors.Is(err, txn.ErrNothing) {
		return note + "nothing to undo\n"
	}
	if len(files) == 0 {
		return note + "error: nothing undone: " + err.Error() + "\n"
	}
	out := note + "undone: " + label + "\nrestored: " + strings.Join(files, ", ") + "\n"
	if err != nil {
		out += "warning: " + err.Error() + "\n"
	}
	if _, err := e.ix.SyncPaths(ctx, files); err != nil {
		out += fmt.Sprintf("warning: index not updated: %v\n", err)
	}
	return out
}

func failed(err error) string {
	if errors.Is(err, txn.ErrPartial) {
		return "error: " + err.Error() + "\n"
	}
	return "error: nothing changed: " + err.Error() + "\n"
}

// fork returns an engine whose refactorings stay in memory.
func (e *Engine) fork() (*Engine, error) {
	ix, err := e.ix.Fork()
	if err != nil {
		return nil, err
	}
	f := New(ix)
	f.servers, f.lspWait, f.base = e.servers, e.lspWait, map[string][]byte{}
	return f, nil
}

// problems verifies the refactorings and returns what they broke.
func (e *Engine) problems(ctx context.Context, sess *Session, t touched) []string {
	v := e.Verify(ctx, sess, "")
	if strings.HasPrefix(v, "error: ") {
		return []string{"  not verified: " + strings.TrimSpace(strings.TrimPrefix(v, "error: "))}
	}
	i := strings.Index(v, "\nproblems (")
	if i < 0 {
		return nil
	}
	v, _, _ = strings.Cut(v[i+1:], "\ninfo:")
	v, _, _ = strings.Cut(v, "\n"+possibleProblems) // uncertain calls are listed by the refactoring
	var bad []string
	for _, l := range strings.Split(strings.TrimSpace(v), "\n")[1:] {
		if strings.HasPrefix(l, "  import cycle") {
			continue // no import was added
		}
		if i := strings.Index(l, " args) expects "); i >= 0 {
			call := l[:strings.LastIndex(l[:i], "(")]
			if !t.params[call[strings.LastIndex(call, " ")+1:]] {
				continue // the call was as wrong before
			}
		}
		if id, ok := strings.CutPrefix(l, "  params differ: "); ok {
			id, _, _ = strings.Cut(id, " ")
			if !t.params[id[strings.LastIndexAny(id, "#.:")+1:]] {
				continue // the declaration was as wrong before
			}
		}
		gone := false // other things with the old name were judged by the refactoring
		for q := range t.renamed {
			gone = gone || strings.HasPrefix(l, "  removed ") && strings.Contains(l, " "+q+" ")
		}
		if !gone {
			bad = append(bad, l)
		}
	}
	return bad
}

func report(bad []string) string {
	if len(bad) == 0 {
		return "verify: no broken call sites or dangling references\n"
	}
	return fmt.Sprintf("problems (%d):\n%s\n", len(bad), strings.Join(bad, "\n"))
}
