---
name: astartes
description: Which astartes tool answers which question about this codebase. Load only if the choice is unclear.
---

- callers, usages: `references`; transitive: `call_graph`
- how a symbol works: `context`; only signature and docs: `describe`
- orientation: `overview`, then `explore`
- code by meaning: `search`; symbol by name: `find_symbol`
- what a change affects: `impact`; broken by an edit: `verify`

Use `grep` for string literals and Read for code you are about to edit. Load deferred tools with one ToolSearch call. If astartes cannot answer something it should, tell the user about the gap.
