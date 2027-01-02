# Queries that work, and why others do not

The examples were run on the astartes repository itself.

## search

It compares your words with names, docs, signatures, calls and summaries. It does not read bodies, and with the default embedder it does not understand paraphrases.

| Query | First hit | Why |
|---|---|---|
| `session dedupe repeated answer` | `Session.Dedupe` | nouns and verbs that its name and doc would use |
| `stop sending the same answer twice` | `conn.send` (wrong) | "send" matches a name; nothing says session or dedupe |
| `bug in verify` | a helper of the benchmark (wrong) | "bug" describes your problem, not the code |
| `paramRange` | `paramRange` | fine, but `references` or `explore` answers the real question directly |

- Poor hits: replace words by what a programmer would have called it, or narrow with `path` and `kinds`. After two tries, `explore` the likely directory instead.
- A message the program prints, a config key, a URL: `grep` for it, then `explore` with `path:line` of the hit.

## references

| Call | Result |
|---|---|
| `name: "Commit"` | 21 places, database transactions mixed with the type you meant |
| `name: "Log.Commit"` | 16 places, only that method |

- Places listed as `uncertain` are undecided, not wrong. Look at the line.
- "no references" does not cover strings and comments. Before deleting something, `grep` for its name.

## explore

| Call | Result |
|---|---|
| `target: "Engine.Verify"` | signature, doc, callees, call sites; the long body may be named under "not included" |
| `target: "Engine.Verify", max_tokens: 6000` | the same with the body |
| `target: "internal/query/verify.go"` | outline of the file; cheaper than reading it |
| `target: "internal/query/verify.go:120"` | the symbol at that line, for example from a stack trace |
| `target: "Budget", view: "impact"` | callers by level, files and tests, before you change it |
| `view: "source"` for five symbols in a row | five answers without their connections; leave `view` out |

## verify

- Once after a set of edits. In the middle of them it reports what you were about to fix anyway.
- `since: "HEAD"` for everything uncommitted, `since: "main"` for a branch.
- `problems` are decided, `possible problems` rest on an unknown receiver type: check those one by one.

## analyze

- `check: "summary"` first, then the check with a surprising count, with `path` to narrow it.
- `unused` under `public` may be used by other repositories.
