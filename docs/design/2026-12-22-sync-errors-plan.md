# Plan: staff resolve sync errors themselves

Plan of 22 December 2026. Olav answered its three questions the same day ("Decided", below). Nothing here is built. It carries out the decisions in [2026-12-22-conflict-resolution.md](2026-12-22-conflict-resolution.md), and widens the screen from duplicates to every refused change. The [prototype](2026-12-22-conflict-resolution-prototype.html) shows the approved layout, side by side, with the other errors added to its list.

## In short

1. The hub sends only the values that changed. No screen.
2. The hub gets three endpoints: list the refused changes, resolve a duplicate in one step, and throw a change away.
3. A DHIS2 app, installed on central and opened through the hub, with one list and three kinds of page: **compare**, **correct** and **wait**.
4. The hub tells staff after login that something needs them.
5. Nurses try the app, then the pilot.
6. Duplicates that are both on central come later, after changes to DHIS2's merge.

Steps 1 and 2 do not depend on each other. Step 3 needs step 2.

## Which errors the app covers

Yes, the same app can show the other sync errors. The hub already keeps every refused change with its error code, central's message and the values entered. DHIS2 2.43 has 129 error codes for tracker imports. Most mean a faulty request or setup and rarely reach a nurse. What matters is what the person can do about it, and that gives three pages.

| Page | When | Codes | What staff do |
|---|---|---|---|
| **Compare** | The record already exists on central | E1064, E1015, E1016, E1039 | Say whether it is the same, choose values, send |
| **Correct** | A value or date is wrong or missing | E1007, E1125, E1302 (value not valid); E1303, E1018, E1090 (compulsory value missing); E1020, E1021 (future date); E1300, E1301, E1306, E1307, E1309, E1314, E1317 (a programme rule) | See what was entered with the field marked, press "Correct in Capture" |
| **Wait** | Someone else must act | E1000, E1003, E1091, E1095, E1099, E1102, E1104 (access); E1010, E1013, E1029, E1041, E1057, E1069, E1305 (programme setup); E1043, E1047, E1083, E1326 (closed or completed); no login for a week; aggregate E1100, E2017, E2022, E2025, E2031; **any code not in this table** | Nothing. They see that the entry is kept and what it waits for |

Not shown: changes to a record that central has deleted (E1082, E1113, E1114, E4017). The hub closes these itself, as today. A change blocked by another (E5000) is shown under the one that blocks it.

This moves the programme rule codes E1300, E1301 and E1306 from "fixed on central" ([4 November](2026-11-04-refused-changes.md)) to "correct". A missing or impossible value is usually for the nurse to fix. If the rule itself is wrong, a hub manager can still resend.

"Correct" opens Capture instead of having its own form. Capture already has the field types, option lists and programme rules, and the link exists on the hub's page today.

**Without a hub, only duplicates remain.** Central does not store what it refuses, so there are no other errors to list. The generic tool is the compare page.

## Step 1: send only the values that changed

**The problem.** Capture web sends every field of the form on an edit, and `null` for the empty ones. Tested on 2.42.7.1 and 2.43.3: haemoglobin was filled in on central, then a save made from the older copy changed only the weight. The haemoglobin was gone. With only the weight sent, it stayed.

**The change.** In `Importer.Import` (`internal/tracker/import.go`), which has the hub's copy from before the save. A person's attribute or an event's data value is left out of what is pushed when all three hold:

- it equals the value in the hub's copy (empty and missing count as equal);
- the record is one central has: sent and accepted, or waiting to be sent after such a version. New and refused records go in full, as today;
- no earlier save of the same record that still waits holds that field.

The last rule prevents a silent loss. A nurse changes the phone, then the village, both offline. If central refuses the first save and accepts the second, the refusal closes. The second save must therefore carry the phone too.

The hub's own copy is made as today. No new table, no migration.

**Always sent: status, dates, coordinates.** Central resets them when they are left out: a completed event becomes active, coordinates and the scheduled date disappear (tested).

**Programme rules are safe.** Central adds its saved values before it runs the rules. A calculated value, a compulsory value and an error rule all behaved correctly with only the weight sent (tested on both versions, each rule first shown to work).

**What this does not solve:**

- Two edits of the same field: the last save wins, as today.
- Status: an older copy still reopens an event that was completed on central (tested).
- Calculated values: if central changed one input meanwhile, Capture's result no longer fits. A completed event is refused (E1307, a "correct" error). An active one keeps the older result.
- eRegisters keeps its own copy in the browser. If that is older than the hub's, an old value looks like a change.
- Saves made online from the hub's copy (`localReads`) go to central as they are. Not measured.

**The overwrite count** counts any newer change on central, also in another field. Change it to compare the update time of the fields the save holds, so that it answers the remaining question: how often do two people change the same field? Check first that central gives an update time per value on both versions. The compare page for that case is built only if the count says so.

**Tests.** First `TestStaleCopyKeepsNewerChange` (`internal/e2e`), which must fail on today's code. Then `TestSecondSaveCarriesTheFirst`, a table test of the comparison, adversarial scenario C1 with its expected result reversed, and the live suite on synthetic, Sierra Leone and Laos, 2.42 and 2.43. Import speed before and after with `internal/perf`.

## Step 2: the hub's endpoints

**Why the hub must take part.** Tested through today's hub on both versions: a refused visit sent to the existing enrollment is accepted by central. But the hub keeps its refused copy under the old person, and all three refusals (person, enrollment, visit) stay open.

**`GET /hub/api/refusals`** gives the open refused changes the user may open, with the page to show, central's message, the author, the values and the link to Capture. The hub decides the page from the code, so that the app does not hold another copy of the code table.

Who sees a change: its author, and a colleague who can read the record and write to its programme. Colleagues get it through the hub's normal access rules, so a user without access to a stage does not see its values.

**`POST /hub/api/refusals/resolve`** moves a refused visit or enrollment to the record that exists, as the signed-in user, online only:

1. Break the glass with the reason given, if the programme is protected.
2. Send the enrollment and visits, attached to the existing record, with the chosen values. All or nothing (`atomicMode=ALL`).
3. Transfer the care, if ticked.
4. In one transaction on the hub: remove the refused copies, mark the saves as discarded, close the refusals. Reuses `replaceRefused` and `Discarded` (`internal/sync/discard.go`), under the push lock.

If the connection drops, the refusal stays open and the user presses again. Central does not make a second visit (tested).

The other answers need no new endpoint. "A different person" is an ordinary save with the corrected ID: tested by a colleague, and all three refusals closed. "A new episode" is two ordinary saves.

**One change to reads.** Online, a colleague who opens a refused registration in Capture gets "not found" from central. For "Correct in Capture" the hub must answer them from its copy, as it does for the author (`ownRefusedRecord`). This holds for edits of existing records too: until the change is resolved, colleagues at the facility see the refused values in Capture, not central's. The rule is the same as for the list: read access to the record and write access to its programme.

**Throwing a change away.** `POST /hub/api/refusals/discard`, for the author's own changes, with what they block. It does what a hub manager's Discard does today, and needs the connection, because the hub first reads central's version. A colleague's change can only be resolved, or discarded by a hub manager.

The hub already keeps a discarded entry for 30 days, but nothing shows it. So the app gets a list "Thrown away": what was entered, by whom, and when it was thrown away, for those 30 days. It is for reading only. Someone who regrets it enters the record again from what they see. A "put back" button is left out until someone needs it.

**Not in the first version:** a refused person with relationships. The app says that a hub manager must handle it.

**Tests.** Move as author and as colleague; a user without access to the stage; central unreachable after step 2, then again; a protected programme; two people resolving the same record; a second visit in a stage that allows one; a request from another site is refused; staff can discard their own change and not a colleague's; a discarded change can be read for 30 days, and not after.

## Step 3: the app

- `apps/sync-errors`, App Platform and `@dhis2/ui`, with the same tools as the Facility Hub app and no other libraries.
- One list, in two groups: "You can resolve" and "Waits for someone else". Behind a link, "Thrown away".
- Names of fields, options and programmes come from the DHIS2 API through the hub.
- Offline: the list, what was entered and "Correct in Capture" work. Comparing waits for the connection.
- Opened at central's own address, it says to open it at the hub's address.
- On a hub that is too old, it says that the hub must be upgraded.
- The release gets a second zip. Installing it and giving the user role access go into the deployment guide.
- Tests: jest for the pages, and a browser run through a hub against 2.42 and 2.43 (`TestSyncErrorsApp`).

## Step 4: telling staff

- After login at the hub: "2 records need you", with a link. Nothing when there are none.
- The section "Your sync errors" on the hub's page becomes a link to the app. It stays as it is where the app is not installed.

## Step 5: try it, then pilot

Three to five nurses resolve prepared cases in the built app, on a test instance. Watch the question "Is this the same person?": a wrong yes puts a visit on another person's record. Change the wording before the pilot if anyone gets it wrong.

## Step 6: duplicates on central

Two requests to the DHIS2 tracker team: let a merge accept two people enrolled in the same programme, and refuse to delete visits that the request did not name. The compare page gets a list of pairs from central after their answer. For pairs in different programmes the merge works today.

## Decided (Olav, 22 December)

1. **Staff may throw away their own refused change**, after a confirmation, as long as it is kept for a while. See "Throwing a change away".
2. **A colleague sees the refused version in Capture while online**, as they do offline.
3. **The app is called "Sync errors".**

## What was tested for this plan

On 22 December 2026, on new instances with the synthetic profile, 2.42.7.1 and 2.43.3. Step 1's claims: against the API. Step 2's claims: through a hub built from `f8f7fd5`, with throwaway tests that are not in the repository. Same results on both versions.

Not tested: Android (on hold, and no tablet was available), eRegisters, relationships, and removing the hub's copy of a moved visit and then fetching it again under its new person. Test the last one first in step 2. If the hub or a tablet handles it badly, the moved visit gets a new UID, derived from the old one so that a repeat makes no second visit.
