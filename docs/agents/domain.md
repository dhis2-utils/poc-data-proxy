# Domain Docs

How the engineering skills should consume this repo's domain documentation when exploring the codebase. This repo is single-context.

## Before exploring, read these

- **`GLOSSARY.md`** at the repo root.
- **`docs/design/`**: the dated design notes are this repo's decision records. Read the ones that touch the area you're about to work in.

If any of these files don't exist, **proceed silently**. Don't flag their absence; don't suggest creating them upfront. The `/domain-modeling` skill (reached via `/grill-with-docs` and `/improve-codebase-architecture`) creates them lazily when terms or decisions actually get resolved.

## File structure

```
/
├── GLOSSARY.md
├── docs/design/
│   ├── 2026-11-04-refused-changes.md
│   └── 2026-11-11-signed-instructions.md
└── internal/
```

A new decision goes into `docs/design/` as `YYYY-MM-DD-<slug>.md`. Do not create `docs/adr/`.

## Use the glossary's vocabulary

When your output names a domain concept (in an item title, a refactor proposal, a hypothesis, a test name), use the term as defined in `GLOSSARY.md`. Don't drift to synonyms the glossary explicitly avoids.

If the concept you need isn't in the glossary yet, that's a signal: either you're inventing language the project doesn't use (reconsider) or there's a real gap (note it for `/domain-modeling`).

## Flag decision conflicts

If your output contradicts a design note in `docs/design/`, surface it explicitly rather than silently overriding:

> _Contradicts docs/design/2026-11-04-refused-changes.md, but worth reopening because…_
