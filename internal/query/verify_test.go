package query

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/astartes/astartes/internal/indexer"
)

// Verify reports what an edit broke, not older problems in the same file.
func TestVerifyOnlyReportsTheEdit(t *testing.T) {
	root := t.TempDir()
	write := func(src string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const before = `package a

func add(a, b int) int { return a + b }

func old() int { return add(1) }

func visit(x, y, z int) {}

func each(visit func(int)) { visit(1) }

func use() int { return add(1, 2) }
`
	write(before)
	ix, err := indexer.New(indexer.Options{Root: root, DBPath: filepath.Join(t.TempDir(), "v.db"), Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	ctx, sess := context.Background(), NewSession()
	sync := func() {
		t.Helper()
		if _, err := ix.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	e := New(ix)
	e.Verify(ctx, sess, "")

	// A body change: neither old's bad call nor the callback is reported.
	src := strings.Replace(before, "{ visit(1) }", "{ visit(2) }", 1)
	write(src)
	sync()
	if out := e.Verify(ctx, sess, ""); !strings.Contains(out, "problems: none") {
		t.Errorf("unrelated problems reported:\n%s", out)
	}

	// A signature change: callers in the same, otherwise untouched file are.
	write(strings.Replace(src, "add(a, b int)", "add(a, b, c int)", 1))
	sync()
	out := e.Verify(ctx, sess, "")
	for _, want := range []string{"a.go:5 add(1 args)", "a.go:11 add(2 args)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}

	// A new bad call inside the edited function is.
	write(strings.Replace(src, "add(1, 2)", "add(1, 2, 3)", 1))
	sync()
	if out := e.Verify(ctx, sess, ""); !strings.Contains(out, "a.go:11 add(3 args)") {
		t.Errorf("new bad call not reported:\n%s", out)
	}
}

// Calls through a receiver of unknown type may be broken by a new parameter.
// They are listed apart, unless they did not fit the old parameters either.
func TestVerifyUnknownReceiver(t *testing.T) {
	const before = "class Client:\n    def send(self, msg): pass\n\ndef run(client, m):\n    client.send(m)\n\ndef other(sock):\n    sock.send(1, 2, 3)\n"
	e := indexed(t, repo{"a.py": before})
	ctx, sess := context.Background(), NewSession()
	e.Verify(ctx, sess, "")
	if err := os.WriteFile(filepath.Join(e.ix.Root(), "a.py"), []byte(strings.Replace(before, "self, msg", "self, msg, timeout", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ix.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	want(t, "cancelled", e.Verify(cancelled, sess, ""), "error: context canceled")
	out := e.Verify(ctx, sess, "") // still covers the change
	want(t, "verify", out, "possible problems (1)", "a.py:5 send(1 args) expects 2", "type of client unknown")
	deny(t, "verify", out, "problems: none", "a.py:8")
	want(t, "analyze", e.Analyze(ctx, "arity", "", 0), "none found", "2 more calls do not fit")
}
