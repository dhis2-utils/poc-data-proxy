# Triage Labels

The skills speak in terms of five canonical triage roles. This file maps those roles to the label strings used in this repo's tracker, `docs/PENDING.md`.

| Label in mattpocock/skills | Label in our tracker | Meaning                                  |
| -------------------------- | -------------------- | ---------------------------------------- |
| `needs-triage`             | `needs-triage`       | Maintainer needs to evaluate this issue  |
| `needs-info`               | `needs-info`         | Waiting on reporter for more information |
| `ready-for-agent`          | `ready-for-agent`    | Fully specified, ready for an AFK agent  |
| `ready-for-human`          | `ready-for-human`    | Requires human implementation            |
| `wontfix`                  | `wontfix`            | Will not be actioned                     |

When a skill mentions a role (e.g. "apply the AFK-ready triage label"), use the corresponding label string from this table.

## How labels are written in PENDING.md

The label is written as a code tag at the start of a `PENDING.md` item, for example: 15. `ready-for-agent` **Windows service start timeout.** …

- A new item from triage is tagged `needs-triage` and goes at the end of its section.
- An item is tagged only when its state is not clear from its section.
- A `wontfix` item is removed from the list; the reason goes in the commit message and in the "Removed …" paragraph.
