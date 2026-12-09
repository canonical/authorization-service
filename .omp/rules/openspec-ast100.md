---
description: Enforce >=80% ASD-STE100 (AST-100) Simplified Technical English and strict OpenSpec invariants on openspec/ Markdown edits
scope: "tool:write(openspec/**/*.md), tool:edit(openspec/**/*.md)"
question: "Does the written or edited OpenSpec Markdown fall below roughly 80% ASD-STE100 (Simplified Technical English) compliance—for example by overusing passive voice, packing multiple requirements into compound sentences, using vague modals or idioms ('might', 'etc.'), leaving TBD/TODO placeholders, or writing requirements without '#### Scenario:' blocks that cover the happy path, validation errors, and edge cases?"
repeatMode: always
---
OpenSpec artifacts (`openspec/**/*.md`) MUST maintain at least 80% ASD-STE100 (`AST-100`) compliance and pass strict OpenSpec validation:
- Write short, active-voice sentences (`<= 25` words target) with one requirement or instruction per sentence.
- Use consistent domain terminology and `SHALL` / `MUST`; eliminate passive voice, idioms, and ambiguous modals (`might`, `should probably`, `etc.`).
- Write behaviour-driven requirements (`SHALL`/`MUST` + `#### Scenario:` blocks) covering happy path, validation errors, and edge cases; keep the rationale in `## Purpose` and internal implementation details in `design.md` / `tasks.md`.
- Replace all `TBD` / `TODO` placeholders in `## Purpose`, keep relative Markdown links valid, and run `openspec validate --all` after every `openspec/` edit.
