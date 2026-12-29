---
name: astartes
description: Which astartes tool answers which question about this codebase. Load only if the choice is unclear.
---

- callers, usages: `references`; for a name that several symbols share, pass `pkg.X`, `Type.X` or an id
- rename a symbol, or change its parameters and all calls: `refactor`
- how a symbol works, structure of a file or dir, repo overview: `explore`; one aspect with `view` (source, describe, callers, callees, types, imports, impact)
- code by meaning or by name: `search`
- broken by an edit: `verify`
- dead code, cycles, hotspots, patterns, index statistics: `analyze`

Use `grep` for string literals and Read for code you are about to edit. Load deferred tools with one ToolSearch call. If astartes cannot answer something it should, tell the user about the gap.
