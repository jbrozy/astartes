package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A template is a workflow the user starts by name; Claude Code shows it as
// /mcp__astartes__NAME. Templates cost no context until they are used.
type template struct {
	name, description string
	arg, argHelp      string
	required          bool
	otherwise         string // replaces {arg} if it is left out
	text              string
}

var templates = []template{
	{"understand", "Explain how a symbol, directory or feature works", "target", "symbol, path or a few words", true, "",
		`Explain how this works in this codebase: {arg}

1. explore(target). For a feature in words, run search first and explore the best hit by its id.
2. Follow only the callees and call sites the explanation needs, with explore on their ids. If a body was left out, raise max_tokens instead of opening the file.
3. Use references for "who uses this".
Do not change files. Answer with the flow from entry point to effect, and name the places as path:line.`},
	{"change", "Plan and make a change, then check what it broke", "task", "what to change", true, "",
		`Make this change: {arg}

1. Find the symbols involved: explore if you know a name, search if not.
2. Before you touch something others use, run explore(id, view=impact): callers by level, affected files and tests.
3. To rename a symbol or change its parameters, use refactor: one call for all places. If it lists uncertain places, look at them and decide; do not edit the places by hand.
4. Make the other edits by hand. Read a file before editing it.
5. When all edits are done, run verify and fix what it lists under problems. Look at possible problems one by one. refactor verifies its own result, so verify is for the edits by hand.
6. Run the project's tests, starting with those that impact named.`},
	{"review", "Check the changes since a git ref for what they break", "since", "git ref, default HEAD", false, "HEAD",
		`Review the changes since {arg}.

1. verify(since="{arg}"): wrong argument counts, removed symbols still in use, new import cycles, changed signatures.
2. For each changed signature with callers, run references(id) and check that the callers still mean the right thing. verify counts arguments; it does not see a changed meaning or type.
3. Read the diff itself for logic errors.
Do not change files. Report the findings by severity with path:line, and say what you did not check.`},
	{"cleanup", "Find dead code and other leftovers that are safe to remove", "path", "path prefix, default the whole repo", false, "",
		`Find code that can be removed or simplified. Path: {arg}

1. analyze(check="unused"), then "duplicates" and "cycles", with the path if one is given.
2. Entries marked public may be used from outside the repo: list them, do not remove them.
3. Before proposing to remove a symbol, run references(id) and grep for its name in strings and configuration, since reflection and registration by name are not seen.
Show the list with a reason per entry and wait for approval before deleting. After deleting, run verify and the tests.`},
}

func addPrompts(s *mcp.Server) {
	for _, t := range templates {
		s.AddPrompt(&mcp.Prompt{Name: t.name, Description: t.description,
			Arguments: []*mcp.PromptArgument{{Name: t.arg, Description: t.argHelp, Required: t.required}}},
			func(_ context.Context, r *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
				v := strings.TrimSpace(r.Params.Arguments[t.arg])
				if v == "" {
					if t.required {
						return nil, fmt.Errorf("%s is missing: %s", t.arg, t.argHelp)
					}
					if v = t.otherwise; v == "" {
						v = "(whole repo)"
					}
				}
				return &mcp.GetPromptResult{Description: t.description, Messages: []*mcp.PromptMessage{
					{Role: "user", Content: &mcp.TextContent{Text: strings.ReplaceAll(t.text, "{arg}", v)}}}}, nil
			})
	}
}
