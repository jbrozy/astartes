---
name: astartes
description: Workflows and query examples for the astartes tools (understand, change, review, clean up code). Load only if the choice of tool is unclear or its answers do not help.
---

## Which tool

- callers, usages: `references`; for a name that several symbols share, pass `pkg.X`, `Type.X` or an id
- rename a symbol, or change its parameters and all calls: `refactor`
- how a symbol works, structure of a file or dir, repo overview: `explore`; one aspect with `view` (source, describe, callers, callees, types, imports, impact)
- code by meaning or by name: `search`
- broken by an edit: `verify`
- dead code, cycles, hotspots, patterns, index statistics: `analyze`

Use `grep` for string literals and Read for code you are about to edit. Load deferred tools with one ToolSearch call.

## Workflows

**Understand.** `search` if you have no name, then `explore` the best id. Leave `view` out: body, callees and call sites come together. If parts are listed as not included, raise `max_tokens` (default 1500) or explore that id; do not open the file for it. Stop when you can answer.

**Change something others use.** `explore` with `view: "impact"` first: callers, files, tests. Renames and parameter changes go through `refactor`. Edit the rest by hand, then `verify` once, then run the tests that `impact` named.

**Review a diff or a branch.** `verify` with `since: "HEAD"` or `since: "main"`, then `references` on each changed signature it lists.

**Remove dead code.** `analyze` with `check: "unused"`, then `references` and a `grep` for the name per candidate. `public` ones may be used from outside. `verify` after deleting.

## Habits

- Ask for several independent things in one turn; the calls can run in parallel.
- Pass the ids that answers print. They are exact, names may be ambiguous.
- `verify` checks calls, references, cycles and declarations, not types or behaviour. Build and test as usual. `refactor` has already verified its result.
- "(unchanged since call #N ...)" means you have the answer already. Repeat the call only if it is gone from your context.
- A last line `next: ...` is a suggestion. Ignore it if it does not fit.

If a query returns nothing useful, read [references/queries.md](references/queries.md). If astartes cannot answer something it should, tell the user about the gap.
