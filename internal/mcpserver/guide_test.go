package mcpserver

import (
	"context"
	"encoding/json"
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

const guideSrc = `package a

// Add sums.
func Add(x, y int) int { return x + y }

func use() int { return Add(1, 2) }

func lone(x int) int { return x }
`

// connect serves a repository with one file. write replaces the file and
// indexes it, like the watcher does.
func connect(t *testing.T) (c *mcp.ClientSession, call func(string, map[string]any) string, write func(string)) {
	t.Helper()
	root, ctx := t.TempDir(), context.Background()
	ix, err := indexer.New(indexer.Options{Root: root, DBPath: filepath.Join(t.TempDir(), "s.db"), Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	write = func(src string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ix.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	write(guideSrc)
	a, b := mcp.NewInMemoryTransports()
	if _, err := New(ix, query.New(ix), 0).Connect(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	if c, err = mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).Connect(ctx, b, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, func(tool string, in map[string]any) string {
		t.Helper()
		res, err := c.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: in})
		if err != nil {
			t.Fatalf("%s %v: %v", tool, in, err)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}, write
}

func next(out string) string {
	_, s, _ := strings.Cut("\n"+out, "\nnext: ")
	return s
}

type args = map[string]any

func TestNextSuggestsVerify(t *testing.T) {
	_, call, write := connect(t)
	look := args{"target": "use", "view": "describe"}
	if n := next(call("explore", look)); n != "" {
		t.Errorf("suggestion without a change: %s", n)
	}
	// harmless: a body, a new function, a signature nobody calls
	src := strings.Replace(guideSrc, "x + y", "y + x", 1)
	src = strings.Replace(src, "lone(x int)", "lone(x, z int)", 1) + "\nfunc fresh() {}\n"
	write(src)
	if n := next(call("search", args{"query": "sums"})); n != "" {
		t.Errorf("suggestion for harmless changes: %s", n)
	}
	src = strings.Replace(src, "Add(x, y int)", "Add(x, y, z int)", 1)
	write(src)
	if n := next(call("references", args{"name": "Add"})); !strings.Contains(n, "signature of Add changed") || !strings.Contains(n, "run verify") {
		t.Errorf("no suggestion after a signature change: %q", n)
	}
	if n := next(call("search", args{"query": "sums"})); n != "" {
		t.Errorf("suggested twice: %s", n)
	}
	if out := call("verify", args{}); !strings.Contains(out, "expects 3") || next(out) != "" {
		t.Errorf("verify:\n%s", out)
	}
	if n := next(call("search", args{"query": "sums", "limit": 3})); n != "" {
		t.Errorf("suggestion after verify: %s", n)
	}
	// a removed symbol that is still used, after the earlier verify
	write(strings.Replace(src, "func Add(", "func Plus(", 1))
	if n := next(call("explore", look)); !strings.Contains(n, "Add is gone") {
		t.Errorf("no suggestion after a removal: %q", n)
	}
}

// refactor verifies itself, and undo restores a verified state.
func TestNextTrustsRefactor(t *testing.T) {
	_, call, _ := connect(t)
	look := args{"target": "use", "view": "describe"}
	if out := call("refactor", args{"target": "Add", "params": "$*, z int", "args": "$*, 0"}); !strings.Contains(out, "changed") || next(out) != "" {
		t.Fatalf("refactor:\n%s", out)
	}
	if n := next(call("explore", look)); n != "" {
		t.Errorf("suggestion after refactor: %s", n)
	}
	call("refactor", args{"undo": true})
	if n := next(call("explore", look)); n != "" {
		t.Errorf("suggestion after undo: %s", n)
	}
}

func TestNextTipsOnce(t *testing.T) {
	_, call, _ := connect(t)
	for round := range 2 {
		for i, name := range []string{"Add", "use", "lone"} {
			n := next(call("explore", args{"target": name, "view": "source"}))
			if want := round == 0 && i == 2; want != strings.Contains(n, "without view") {
				t.Errorf("round %d, call %d: %q", round, i, n)
			}
		}
		call("analyze", args{"check": "summary"}) // ends the row
	}
	if n := next(call("analyze", args{"check": "unused"})); !strings.Contains(n, "references(id)") {
		t.Errorf("unused: %q", n)
	}
}

func TestPrompts(t *testing.T) {
	c, _, _ := connect(t)
	ctx := context.Background()
	l, err := c.ListPrompts(ctx, nil)
	if err != nil || len(l.Prompts) != len(templates) {
		t.Fatalf("%d prompts, %v", len(l.Prompts), err)
	}
	for _, p := range l.Prompts {
		for _, v := range []string{"XYZ", ""} {
			r, err := c.GetPrompt(ctx, &mcp.GetPromptParams{Name: p.Name, Arguments: map[string]string{p.Arguments[0].Name: v}})
			if v == "" && p.Arguments[0].Required {
				if err == nil {
					t.Errorf("%s: accepted without %s", p.Name, p.Arguments[0].Name)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s: %v", p.Name, err)
			}
			if text := r.Messages[0].Content.(*mcp.TextContent).Text; strings.Contains(text, "{arg}") || !strings.Contains(text, v) {
				t.Errorf("%s:\n%s", p.Name, text)
			}
		}
	}
}

// What every session pays for must stay small, whether the tools are used or not.
func TestUpfrontCost(t *testing.T) {
	c, _, _ := connect(t)
	l, err := c.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	size := len(instructions)
	for _, x := range l.Tools {
		if upfront[x.Name] {
			schema, _ := json.Marshal(x.InputSchema)
			size += len(x.Name) + len(x.Description) + len(schema)
		}
	}
	if tokens := size / 4; tokens > 1000 {
		t.Errorf("instructions and upfront tools take ~%d tokens", tokens)
	}
}
