# Issue tracker: docs/PENDING.md

Open work for this repo is tracked in `docs/PENDING.md`. GitHub Issues are not used: the repository is public, and reviews and plans are kept private. Do not run `gh issue create`.

## Conventions

- **An item** is a numbered entry in one section of `PENDING.md` (Decide, Build or fix, Run, Prepare, and the others in the file). Its number is its identifier: "item 15".
- **Add an item** at the end of its section, with the next free number. Never renumber: other documents refer to item numbers.
- **Triage state** is a tag at the start of the item (see `triage-labels.md`). An item without a tag keeps the meaning its section gives it.
- **Answers and decisions** go inside the item, marked `**Answered:**` with the date.
- **Close an item** by removing it, and record the removal in the dated "Removed …" paragraph at the top of the file. A fixed finding also goes into `docs/FINDINGS.md` with its test.
- **Private material** (reviews, session results, plans) goes into the private notes at `notes/docs/`, not here. See AGENTS.md, "Private notes".

## Pull requests as a triage surface

**PRs as a request surface: no.** _(Set to `yes` if this repo treats external PRs as feature requests; `/triage` reads this flag.)_

## When a skill says "publish to the issue tracker"

- A single ticket: add an item to `PENDING.md`.
- A spec: write it to `docs/design/YYYY-MM-DD-<slug>-design.md`, then add one `PENDING.md` item that points to it, tagged `` `ready-for-agent` ``.
- A set of tickets from a spec: one `PENDING.md` item per ticket. Each item names the spec file and has a `Blocked by: item N, item N` line where needed.

## When a skill says "fetch the relevant ticket"

Read the numbered item in `PENDING.md`, and any spec or note it points to.

## Wayfinding operations

Used by `/wayfinder`. The map and its tickets live in the private notes, because they are working material.

- **Map**: `notes/docs/plans/YYYY-MM-DD-<effort>.md` (Notes / Decisions so far / Fog).
- **Child ticket**: a numbered `## NN. <question>` section in the same file, with `Type:` (`research`/`prototype`/`grilling`/`task`), `Status:` (`open`/`claimed`/`resolved`) and, where needed, `Blocked by: NN, NN`.
- **Frontier**: the first section that is open, unclaimed and has no unresolved blocker.
- **Claim**: set `Status: claimed` and save before any work.
- **Resolve**: write the answer under the section, set `Status: resolved`, and add one line to Decisions so far. When the effort ends, move the work it produced into `PENDING.md` items.
