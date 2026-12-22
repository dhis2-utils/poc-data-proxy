# Resolving duplicates and double edits: which screen, and where

Exploration of 22 December 2026, decided by Olav the same day ("Decided", below). Nothing here is built. The clickable prototype is [2026-12-22-conflict-resolution-prototype.html](2026-12-22-conflict-resolution-prototype.html): open the file in a browser. It has made-up data and sends nothing.

## The question

A person registered offline may already exist on central with the same unique ID. An enrollment may already exist, or a record may have been edited in two places. How do facility staff resolve this themselves, comparing their version with central's? Could the same tool remove duplicates that have nothing to do with a hub?

Today a refused change can be corrected by its author, or resent or discarded by a hub manager ([refused changes](2026-11-04-refused-changes.md)). No screen shows both versions, and nobody can move a refused visit to the person who already exists. Staff must type it again.

## Short answer

- **A refused duplicate needs no merge.** It never reached central. The hub can send the visit again, attached to the person or enrollment that exists. A facility nurse's ordinary rights are enough. Tested for every case below.
- **Two duplicates that are both on central are a different and harder problem.** DHIS2 has a merge API, but it refuses two people enrolled in the same programme, and a manual merge deletes the visits it is not told about.
- **The two can share a screen, but not the code that saves.** Build it for hub cases first, as a DHIS2 app that also runs on central.

## The cases

"Works" means accepted by central, sent as a nurse at the facility, about a person registered at a neighbouring facility in an open programme.

| Case | Central's answer | Way out | Result |
|---|---|---|---|
| Same unique ID, same person, already enrolled | E1064 | Send the visit to the existing enrollment | Works |
| Same unique ID, same person, not enrolled | E1064 | Send the enrollment and visit for the existing person | Works |
| Same unique ID, different person | E1064 | Correct the ID and send the same record | Works |
| Already enrolled | E1015, E1016 | Send the visit to the existing enrollment | Works, also when that enrollment is completed |
| Already enrolled, but this is a new episode | E1015 | Complete the old enrollment, then send the new one | Works. Not possible where the programme enrols once only (E1016) |
| Second event in a stage that allows one | E1039 | Update the event that exists | Works |
| Same ID, held by a person the user cannot see | E1064 | Correct the ID, or hand it to the district | A search returns nothing. The screen can only say that the ID is taken |
| Person's programme record protected, at another facility | E1102 | Give a reason (break the glass), then send | Works |
| Same record edited in two places | None: the last save wins | See "Edits in two places" | |
| Same person, no unique ID | None: central accepts both | Never appears as a refusal | Two people on central |

The last row matters most for the wider question. Without a unique ID, or when it is left empty, neither the hub nor central notices the duplicate. This screen does not find those.

After the visit is attached, the other facility still owns the person's programme record, so this hub does not keep it offline. The prototype therefore offers to take over the care (a permanent transfer). A nurse can do this in an open programme, and in a protected one after giving a reason.

### Edits in two places

The decisions of 4 and 17 November stand: do not hold such saves, count them, and decide after the pilot. Two things are new:

- **Central keeps the values an update leaves out**, for a person's attributes and for an event's data values, also when a compulsory value is left out. This answers the open check in OPERATIONS.md, "Offline edits and newer changes on central". The hub could send only the values that changed. Then two people who edit different fields no longer undo each other, and no screen is needed.
- What remains is two people changing the same field. The prototype shows this case ("Sarah Akello"). Build it only if the counts show that it happens.

## What DHIS2 and Android offer

- **Merge API** (`/api/potentialDuplicates`). Any user who can read both people can report a pair. Merging needs the authority `F_TRACKED_ENTITY_MERGE`, and both people registered in the user's own capture org units, so a facility nurse cannot merge across facilities.
  - Different programmes: works. Enrollments and visits move, and keep their UIDs, author and owning facility.
  - Same programme: refused with 409, also when one enrollment is completed.
  - Same programme, manual merge without naming that enrollment: answers 200, and the enrollment and its visits are gone. The API documentation says that remaining data is deleted. A tool must never offer this without saying so.
  - Visits cannot be moved by hand either: central refuses to change an event's enrollment (E1128) or an enrollment's person (E1127). A tool would have to enter them again, under the name of whoever does it.
- **No app uses it.** Capture's source has no call to this API. Capture warns about possible duplicates before a registration is saved. In Jira, the epic DHIS2-11394 is pending, and the stories for a merge screen (DHIS2-6002, DHIS2-4711, DHIS2-12354) are not done.
- **Android Capture without the hub** marks the record "Sync Error" and names the attribute that is not unique (read in the SDK, not run on a tablet for this note). It has code to describe the error; none was found that compares or merges.

## Where the screen could live

| Option | For | Against |
|---|---|---|
| **A. A DHIS2 app**, opened through the hub and on central | Uses the App Platform and `@dhis2/ui`. Gets field names, option names and translations from the API. The same app can later handle pairs on central | One more app to install on central. Must keep working with older hubs |
| B. The hub's own page | Nothing to install. Already shows staff their own refusals | Hub only. The hub keeps no names for attributes and data elements. The page mixes staff and technical matters |
| C. A plugin in Capture | Staff are already there | Shows only on a record that is open, and needs a page layout per programme. Useful later as a link to A |
| D. The Facility Hub app on central | Exists | Values are masked before they leave the hub, so there is nothing to compare. Keep it that way |

Recommended: A. If duplicates on central are out of scope for good, B is cheaper.

"Opened through the hub" means an ordinary DHIS2 web app, installed on central in App Management like any other. Staff open it at the hub's address, as they open Capture, and the hub passes on and keeps its files. Two things differ from other apps:

- For the refused changes it calls the hub's own endpoints ("What the hub would need"), because those values exist only on the hub. Opened at central's address, the app finds no hub and shows only what concerns central.
- Staff need access to the app in their user role, as for any app.

Neither Capture app can show a refusal, so staff must be told somewhere else. The hub could show "2 records need you" right after login.

## Which layout

The prototype has three, on the same seven cases. Change layout with the arrows at the bottom.

1. **Side by side**: a list, one question, then a table with both versions and the result.
2. **Step by step**: one question per screen, with a summary before sending.
3. **One record**: the record as it will be, with your changes marked.

Recommended: side by side. "Is this the same person?" is the decision that does harm when it is wrong, and it needs both records in full view. The same table serves a data manager on central. Step by step is easiest to follow, but hides the other fields after the first question. No layout has been tried with staff: show it to three to five nurses before building.

Rules in all three:

- The question about the person comes first, before any field.
- "I am not sure" is always possible, and sends nothing.
- Central's value is preselected for a person who exists. For two edits of the same field nothing is preselected.
- The button says what it does, under a list of what will happen.
- Offline, staff see what they entered. Comparing and sending wait for the connection.

## What the hub would need

1. An answer with the user's open refusals per record, with values. `ownRefusals` (`internal/ui/refusals.go`) collects most of it for the hub's page.
2. One "resolve" call. The hub sends the new payload as the user. When central accepts it, the hub turns the refused person and enrollment into tombstones and closes the issues, as Discard does today (`internal/sync/discard.go`). This must be one step on the hub, so that a lost connection does not leave it half done.
3. The visit keeps its UID. Sent twice, central still holds one (tested).

Finding the person on central needs nothing new: the app searches by the unique ID, as the user, through the hub.

To test before building: what a tablet does when a visit it holds under one person comes back under another.

## Proposed order

1. Send only the values that changed. No screen.
2. The app, for the hub's refusals: same ID, already enrolled, one event per stage.
3. Ask the DHIS2 tracker team for two changes to the merge: accept two enrollments in the same programme, and refuse to delete visits that were not named.
4. Pairs on central, in the same app, after the answer to 3.

## Decided (Olav, 22 December)

1. **Where**: a DHIS2 app, installed on central and opened through the hub (A).
2. **Layout**: side by side, approved. Three to five nurses try the built app before the pilot.
3. **Who may resolve**: any colleague at the facility who can open the record. The change is sent in their own name. Offline, a colleague with access to the programme can already open a refused registration in Capture, with its values. Online they get "not found" (tested through a hub, 22 December). So this adds the online case and the list.
4. **Details of a person another facility registered**: staff may change them while resolving, with central's value preselected.
5. **Taking over the care**: offered on the screen, never preselected.
6. **Order**: as in "Proposed order". The detailed plan, which also covers the other sync errors, is [2026-12-22-sync-errors-plan.md](2026-12-22-sync-errors-plan.md).

## What was tested

On 22 December 2026, on new instances with the synthetic profile, DHIS2 2.42.7.1 and 2.43.3, straight against the API as the profile's users. All cases above gave the same result on both versions. The prototype was clicked through in all three layouts, at desktop and phone width.

Not tested: Android, eRegisters, and entering visits again for a same-programme merge. What was tested later the same day through a hub, and with programme rules, is in the plan.
