package mcpserver

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/astartes/astartes/internal/indexer"
	"github.com/astartes/astartes/internal/query"
)

// Every view and check is reachable through the tools a client sees.
func TestTools(t *testing.T) {
	root := t.TempDir()
	src := "package a\n\ntype T struct{}\n\n// Add sums.\nfunc Add(x, y int) int { return x + y }\n\nfunc use() int { return Add(1, 2) }\n"
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	ix, err := indexer.New(indexer.Options{Root: root, DBPath: filepath.Join(t.TempDir(), "s.db"), Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	ctx := context.Background()
	if _, err := ix.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	a, b := mcp.NewInMemoryTransports()
	if _, err := New(ix, query.New(ix), 0).Connect(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	c, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	list, err := c.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range list.Tools {
		if up := x.Meta["anthropic/alwaysLoad"] == true; up != upfront[x.Name] {
			t.Errorf("%s: loaded upfront = %v", x.Name, up)
		}
		if x.Annotations.ReadOnlyHint == (x.Name == "refactor") {
			t.Errorf("%s: wrong read-only hint", x.Name)
		}
	}
	if len(list.Tools) != 6 {
		t.Errorf("%d tools", len(list.Tools))
	}

	type args = map[string]any
	call := func(tool string, in args) string {
		t.Helper()
		res, err := c.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: in})
		if err != nil {
			t.Fatalf("%s %v: %v", tool, in, err)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
	for _, x := range []struct {
		tool string
		in   args
		want string
	}{
		{"references", args{"name": "Add"}, "8 (def use): func use()"},
		{"explore", args{}, "repo "},
		{"explore", args{"target": "a.go"}, "function Add"},
		{"explore", args{"target": "Add"}, "return x + y"},
		{"explore", args{"target": "a.go", "start": 8, "end": 8}, "a.go:8-8"},
		{"explore", args{"target": "Add", "view": "source"}, "a.go:6-6"},
		{"explore", args{"target": "Add", "view": "describe"}, "called by"},
		{"explore", args{"target": "Add", "view": "callers"}, "a.go#use"},
		{"explore", args{"target": "use", "view": "callees"}, "a.go#Add"},
		{"explore", args{"target": "T", "view": "types"}, "bases (up)"},
		{"explore", args{"target": "T", "view": "outline"}, "struct"},
		{"explore", args{"target": "a.go", "view": "imports"}, "imported by"},
		{"explore", args{"target": "Add", "view": "impact"}, "callers depth 1"},
		{"explore", args{"target": "Add", "view": "nope"}, "unknown view"},
		{"search", args{"query": "sums"}, "a.go#Add"},
		{"search", args{"query": "Add", "by": "name", "kinds": []string{"function"}}, "a.go#Add"},
		{"search", args{"query": "Ad", "by": "substring"}, "a.go#Add"},
		{"verify", args{}, "verify:"},
		{"analyze", args{}, "unused:"},
		{"analyze", args{"check": "unused"}, "unused"},
		{"analyze", args{"check": "patterns"}, ""},
		{"analyze", args{"check": "index"}, "files: 1"},
		{"analyze", args{"check": "reindex"}, "files: 1"},
		{"refactor", args{"target": "Add", "rename": "Sum", "params": "$*, z int", "args": "$*, 0"}, "changed 2 sites"},
	} {
		if out := call(x.tool, x.in); !strings.Contains(out, x.want) {
			t.Errorf("%s %v: missing %q in:\n%s", x.tool, x.in, x.want, out)
		}
	}
	// no watcher runs here: references must notice new files itself
	if err := os.WriteFile(filepath.Join(root, "new.go"), []byte("package a\n\nfunc late() int { return Sum(1, 2, 3) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := call("references", args{"name": "Sum"}); !strings.Contains(out, "(def late)") {
		t.Errorf("new file missing in:\n%s", out)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "a.go")); !strings.Contains(string(got), "return Sum(1, 2, 0)") {
		t.Errorf("file not changed:\n%s", got)
	}

	steps := []args{{"target": "late", "rename": "soon"}, {"target": "soon", "params": "n int", "args": "1"}}
	for _, x := range []struct {
		in   args
		want string
	}{
		{args{"steps": steps, "target": "Sum"}, "not both"},
		{args{"steps": steps, "undo": true}, "undo goes alone"},
		{args{}, "pass target, steps or undo"},
		{args{"steps": steps, "dry_run": true}, "preview, nothing changed"},
		{args{"steps": steps}, "changed 1 files in 2 steps"},
		{args{"undo": true}, "undone: 2 steps"},
		{args{"undo": true}, "nothing to undo"},
	} {
		if out := call("refactor", x.in); !strings.Contains(out, x.want) {
			t.Errorf("refactor %v: missing %q in:\n%s", x.in, x.want, out)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(root, "new.go")); !strings.Contains(string(got), "func late() int") {
		t.Errorf("not undone:\n%s", got)
	}
}
