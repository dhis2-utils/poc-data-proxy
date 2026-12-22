# An individual hub on a laptop (feasibility)

A study, written 22 December 2026 on 10dc00e. Nothing here is built. The question: can the hub also run on one person's laptop, for outreach without internet, and later sync to central or to a facility hub? And can one Windows installer offer both kinds?

Terms: a **facility hub** is the hub as it is today. An **individual hub** is the same program serving only the laptop it runs on. **Central** is the national DHIS2.

## Answer

| Question | Answer |
|---|---|
| An individual hub that syncs with central | Feasible, with little new code. Over 90 % of the hub is used unchanged. |
| Used at a facility that already has a hub | Not today: setting it up asks to replace the facility hub. A small change fixes that. |
| Syncing through a facility hub | Feasible: it worked in a trial with about 30 more lines. Making it safe takes much more than that, mostly testing. |
| Syncing sometimes with a facility hub and sometimes with central | No. In the trial an older edit silently replaced a newer one on central. |
| One installer with a choice | Feasible, and the smallest part of the work. |

**Recommendation:** build the individual hub with central as its only server. Add syncing through a facility hub only if a pilot shows the need. First ask those who want it which app and which devices they use (next section).

## Who needs it

The first question for each request is whether a tablet would do. Android Capture already works offline for one person, and DEPLOYMENT.md already advises against a hub where staff each capture their own patients on their own tablet.

What is left is people who work on a laptop:

- **Capture web.** The clearest gain. The DHIS2 implementation guide says its own offline support works only while the browser window stays open, and points to Android Capture where there is no internet ([Mobile vs Web](https://docs.dhis2.org/en/implement/tracker-implementation/build-your-tracker-programs.html#mobile-vs-web)).
- **Aggregate Data Entry.** Some gain: the app queues entries in the browser itself, but not per user.
- **eRegisters.** Little gain: it already keeps its own copy in the browser.

Android Capture on the laptop is not a way out: Microsoft ended support for Android apps on Windows 11 in March 2025 ([The Register](https://www.theregister.com/2024/03/05/windows_subsystem_android/)).

## What was tried

Two hubs in one test, against the test suite's fake central, with 44 lines of throwaway changes. The existing end-to-end tests still passed with them. Not tried: a real DHIS2, a real laptop, Windows, or any app in a browser.

| Trial | Result |
|---|---|
| Second hub set up for the same facility, code unchanged | Set-up stops and asks to replace the first hub. By the code, going on retires the facility hub, which then stops serving patient data offline. |
| Individual hub beside a facility hub, both syncing with central | Works. A person registered offline on the laptop reached central, then the facility hub at its next sync. |
| Individual hub behind a facility hub, code unchanged | Set-up fails. The hub signs in with access tokens, and a facility hub accepts only passwords and its own sessions (401). |
| The same, with the facility hub accepting tokens | Works, also with the facility's internet down: the laptop handed over its registration, the facility hub showed it offline, and central later recorded it with the right author. |
| Facility hub restarted without internet, so locked | The laptop took the facility hub's 401 for central refusing the account. It kept the unsent registration, but **refused its own user's offline login** afterwards. |
| Laptop syncs through the facility hub, then straight with central | Monday's edit waited on the facility hub. The laptop synced with central and showed the old value again. Tuesday's edit went straight to central. Then the facility hub sent Monday's edit, and **central ended with Monday's value**, with no warning. |

## The individual hub, syncing with central

Reused as it is: the encrypted store, logins, offline searches and saves, the outbox, refused changes, aggregate forms, pulls, and upgrades. That is about 28 000 of 30 000 lines of Go. Not needed: the Pi's network set-up and `dhis2.local`. The USB stick copy is optional.

What must change:

| Part | Change |
|---|---|
| Registration on central | An individual hub gets its own kind of entry. It neither replaces a facility hub nor is offered for replacement when one is set up. |
| Who may set one up | Today only the hub owners group. Individual hubs need a group of their own, so that a country decides who carries patient data on a laptop. |
| Approval | Today a hub manager phones each facility for a 16-character code and creates a DHIS2 account per hub. That does not scale to laptops. An individual hub can use its user's own token, as a hub does before approval. But a hub without approval ignores the country's settings for retention and reserved IDs, so it needs a simpler way to trust them. |
| Reserved IDs | 500 per attribute per hub by default. With a pattern that allows 1000 per facility, one facility hub and one laptop take them all. Use a much smaller number, such as 50. |
| Network | Listen on the laptop itself only. No firewall opening. No `dhis2.local`: today's installer points that name at the PC itself, so the laptop could not open the facility hub. |
| Screens not opened before | The hub keeps the screens its users have opened online. With one user, a programme never opened is missing in the field; this was already seen in the demo of 13 November (FINDINGS.md). It needs a "Prepare for offline" step that loads the user's programmes, forms and working lists, and shows "Ready, last synced 08:10". |
| Facility Hub app | Show individual hubs separately, with their user, and let a manager revoke a lost laptop. |

At a facility with a hub, staff use `dhis2.local` there and the laptop's own address when out. Once both are online, outreach data reaches the facility hub through central, normally within about half an hour.

**Limits that stay:**

- **One org unit per hub.** Fine for outreach recorded at the parent facility. Not for someone who covers several facilities or villages: about 50 places in the code use the one org unit, searches included.
- **Users with two-factor login** cannot use the hub ([2026-11-04-two-factor.md](2026-11-04-two-factor.md)).
- **Conflicts and duplicates** grow with the number of hubs and the days offline: the last save to reach central wins (PENDING.md, item 3).

The same change to registration would also allow a second hub for an outreach **team**, such as a Pi with its own Wi-Fi. That may fit some requests better than a hub per person.

## Syncing through a facility hub

What it adds is narrow: colleagues see the outreach data while the facility's internet is still down. When the internet works, syncing with central gives the same result.

What it would take:

1. The facility hub recognises the laptop's token, also offline and after a restart.
2. When it cannot check a token, it answers "try again later", never 401.
3. The laptop's server is chosen at set-up, central or the facility hub, and stays fixed. Changing it needs an empty outbox on the laptop and confirmation that the facility hub has sent everything on.
4. The laptop shows "handed to the facility hub", not "sent". If central refuses a change later, today only the facility hub knows.
5. A way out when the facility hub is replaced, reset or broken while it holds the laptop's changes.
6. Aggregate data: the laptop's pull failed (503) against a facility hub without internet. Saves are sent first, so they are not affected.

The code is modest. The testing is not: every scenario for lost links, restarts, refusals and replaced hubs gets a second hop.

## Risks that code does not remove

- **Patient data on laptops.** Each individual hub holds everything its user may see at the facility, for a large facility several gigabytes. It is encrypted, but one user's password protects it, and without a TPM a thief can guess offline. Laptops travel and get lost more often than a hub on a wall. Require a TPM, set a short retention, and have the data protection lead agree first.
- **Support.** A country may have tens of facility hubs but hundreds of laptops, each different, often without local IT. Decide who supports them before offering this.
- **Load on central** is not a concern per laptop: about 500 requests in an 8-hour day plus a ping a minute, against about 9400 requests a day for a facility hub with 60 users. This was counted on the small fake central; a real configuration asks for more.

## The installer

One installer, one new page: "For a facility" or "For this PC only". The second skips the firewall rules, the `dhis2.local` line and "Keep this PC awake", and writes different settings. The service, the encryption, the TPM and the upgrades stay the same.

- **Administrator rights** are still needed. An install without them existed until 22 November and was dropped, mainly because that hub could serve only its own PC. For an individual hub that is what is wanted, so it could come back if ministries lock their laptops. It had faults of its own to fix (FINDINGS.md, item 50).
- **Two open items block both kinds:** the code-signing certificate (PENDING.md, item 37) and a run on a real Windows PC (item 15). The certificate matters more here, since individuals install without help and Windows would warn them.

## Order of work

1. Ask the people who requested it: which app, laptop or tablet, one person or a team, one org unit or several.
2. Get the certificate and run the facility hub on a real PC, as already planned.
3. Build the individual hub with central as its server, and test it against DHIS2 2.42 and 2.43 and on a real laptop: sleep, changing networks, a week offline.
4. Pilot with a few outreach workers at facilities with and without a hub.
5. Decide on syncing through a facility hub from what the pilot shows.

## To decide

1. **One person, or one PC?** Proposed: one PC. Anyone assigned to the facility can log in on it, as on a facility hub. It needs no extra code, and saves keep their author.
2. **Who approves an individual hub?** Proposed: membership of a group on central, with no code by phone.
3. **Is a TPM required?** Proposed: yes for individual hubs, though it stays optional for facility hubs.

**Until this is built:** do not install today's Windows hub on a laptop for a facility that already has a hub. Set-up offers to replace the facility hub, and accepting retires it.
