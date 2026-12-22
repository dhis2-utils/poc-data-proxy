# An individual hub on a laptop (feasibility)

A study, written 22 December 2026 on 10dc00e. Nothing here is built. The question: can the hub also run on one person's laptop, for outreach without internet or for a facility whose own network (LAN) fails, and later sync to central or to a facility hub? And can one Windows installer offer both kinds?

Terms: a **facility hub** is the hub as it is today. An **individual hub** is the same program serving only the laptop it runs on. **Central** is the national DHIS2.

## Answer

| Question | Answer |
|---|---|
| An individual hub that syncs with central | Feasible, with little new code. Over 90 % of the hub is used unchanged. |
| Used at a facility that already has a hub | Not today: setting it up asks to replace the facility hub. A small change fixes that. |
| Syncing through a facility hub | Feasible, and it keeps a laptop user working when the LAN fails. It worked in trials with about 30 more lines. Making it safe takes much more than that, mostly testing. |
| Syncing sometimes with a facility hub and sometimes with central | No. In the trial an older edit silently replaced a newer one on central. |
| Users with two-factor login | Feasible. At first the hub sends their changes only while they are logged in, which needs nothing on central. Later it can work as Android Capture does, where the country turns on DHIS2's own OAuth server. |
| One installer with a choice | Feasible, and the smallest part of the work. |

**Plan:** both servers from the start. Each laptop gets one server at set-up, central or its facility's hub, and keeps it. Build syncing with central first, since syncing through a facility hub needs all of it as well. Then add the facility hub as a server, sooner if the pilot shows that LANs fail often.

## Who needs it

**Outreach.** One person works where there is no internet. The first question is whether a tablet would do: Android Capture already works offline for one person. What is left is people who work on a laptop, and Android Capture is no way out there: Microsoft ended support for Android apps on Windows 11 in March 2025 ([The Register](https://www.theregister.com/2024/03/05/windows_subsystem_android/)).

**A LAN that fails.** Without the router, nobody reaches the facility hub. In a power cut the router and desktop PCs stop, while laptops run on their batteries. With an individual hub each laptop user goes on alone until the LAN is back. How often this happens is not measured; [CONNECTIVITY.md](../CONNECTIVITY.md) covers internet links only. A UPS on the router, or the Pi's own Wi-Fi, is cheaper and helps every device, so do that first.

**Web apps without offline support of their own.** This is the strongest reason in the long run:

- Capture web's own offline support works only while the browser window stays open, says the DHIS2 implementation guide ([Mobile vs Web](https://docs.dhis2.org/en/implement/tracker-implementation/build-your-tracker-programs.html#mobile-vs-web)).
- A custom app that keeps its own copy must solve sync, conflicts, encryption and several users on one PC by itself. The browser may also delete the copy when it runs short of space, unsent changes included, unless it has agreed to keep it.
- The hub solves these once, for every app, in an encrypted store outside the browser.

Two conditions for custom apps:

- **The hub answers offline only the requests it knows:** tracker data and aggregate data entry. Analytics, files, deletes and writes to the data store need a connection. App developers need a published list of what works offline.
- **The app must rely on the hub.** An app that keeps its own copy as well still leaves patient data unencrypted in the browser.

## What was tried

Two hubs in one test, against the test suite's fake central, with about 45 lines of throwaway changes. Not tried: a real DHIS2, a real laptop, Windows, or any app in a browser.

| Trial | Result |
|---|---|
| Second hub set up for the same facility, code unchanged | Set-up stops and asks to replace the first hub. By the code, going on retires the facility hub, which then stops serving patient data offline. |
| Individual hub beside a facility hub, both syncing with central | Works. A person registered offline on the laptop reached central, then the facility hub at its next sync. |
| Individual hub behind a facility hub, code unchanged | Set-up fails. The hub signs in with access tokens, and a facility hub accepts only passwords and its own sessions (401). |
| The same, with the facility hub accepting tokens | Works, also with the facility's internet down: the laptop handed over its registration, the facility hub showed it offline, and central later recorded it with the right author. |
| Facility hub restarted without internet, so locked | The laptop took the facility hub's 401 for central refusing the account. It kept the unsent registration, but **refused its own user's offline login** afterwards. |
| Laptop syncs through the facility hub, then straight with central | Monday's edit waited on the facility hub. The laptop synced with central and showed the old value again. Tuesday's edit went straight to central. Then the facility hub sent Monday's edit, and **central ended with Monday's value**, with no warning. |

**When the LAN fails.** The facility had no internet, and the laptop lost the LAN as well:

| | Laptop syncs through the facility hub | Laptop syncs with central |
|---|---|---|
| Its user goes on registering people | yes | yes |
| Its user finds a person a colleague registered that morning | yes | no |
| Colleagues find what the laptop registered | once the LAN is back | once the internet is back |
| Everything reached central in the end, with the right author | yes | yes |

The laptop does not replace the facility hub during the outage: it serves only the people who log in on that laptop.

Then saves went through the laptop twice a second while the LAN failed for 100 seconds, in three ways. Every save was accepted and reached central.

| The LAN | Saves | The slowest |
|---|---|---|
| Cut cleanly | 224 | 15 ms |
| On and off every 4 seconds | 224 | 15 ms |
| Silent: connected, but nothing gets through | 95 | **60 seconds** |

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

This suits a facility without a hub, and outreach where the facility's internet works most days: outreach data then reaches a facility hub through central, normally within about half an hour.

**Limits that stay:**

- **One org unit per hub.** Fine for outreach recorded at the parent facility. Not for someone who covers several facilities or villages: about 50 places in the code use the one org unit, searches included.
- **One copy.** Unsent changes are lost with the laptop. A facility hub also copies them to its USB stick.
- **Conflicts and duplicates** grow with the number of hubs and the days offline: the last save to reach central wins (PENDING.md, item 3).

The same change to registration would also allow a second hub for an outreach **team**, such as a Pi with its own Wi-Fi. That may fit some requests better than a hub per person.

## Syncing through a facility hub

Compared with syncing with central, it adds two things while the facility has no internet: the laptop holds what colleagues recorded, up to its last sync, and colleagues get the laptop's data as soon as the LAN is back.

The user always opens the laptop's own address, at the facility and away. The laptop passes requests on to the facility hub while it can, and answers by itself when it cannot. Away from the facility it waits until it is back, even where there is internet.

What it would take:

1. The facility hub recognises the laptop's token, also offline and after a restart.
2. When it cannot check a token, it answers "try again later", never 401.
3. The laptop accepts the facility hub's session at login. Today it looks only for DHIS2's own cookie, so in the trial every save after a normal login was refused until one line was changed.
4. The laptop gives up on a silent LAN after a few seconds, not 60.
5. The laptop's server is chosen at set-up and stays fixed. Changing it needs an empty outbox on the laptop and confirmation that the facility hub has sent everything on.
6. The laptop shows "handed to the facility hub", not "sent". If central refuses a change later, today only the facility hub knows.
7. A way out when the facility hub is replaced, reset or broken while it holds the laptop's changes.
8. Aggregate data: the laptop's pull failed (503) against a facility hub without internet. Saves are sent first, so they are not affected.

The code is modest. The testing is not: every scenario for lost links, restarts, refusals and replaced hubs gets a second hop.

### Could a laptop take over as the facility hub?

Not easily, and it is not proposed. Colleagues who have not logged in on the laptop before could not log in, since it needs an online login first. It holds only what its own users may see. Their devices would not trust its certificate. And when the old hub came back with unsent changes, older edits could replace newer ones, as in the trial.

The hub already has a safer way: move the disk or data folder to another machine, or restore from the USB stick ([DEPLOYMENT.md](../DEPLOYMENT.md), "Replacing or moving a hub"). A moved disk brings all the data. A restore from the stick brings the logins, the certificate and the unsent saves, but needs internet to fetch the rest.

## Two-factor login

Today a user with two-factor login cannot work through the hub: central refuses the access token the hub uses for them ([2026-11-04-two-factor.md](2026-11-04-two-factor.md)).

**What Android Capture does.** From version 3.5, on DHIS2 43 with OAuth turned on, the user logs in on the server's own page, which asks for the code. The app then keeps a token for that device. Offline it asks for a 4-digit code the user chose, not the two-factor code ([documentation](https://docs.dhis2.org/en/use/android-app/android-specific-features.html#capture_app_generic_login_oauth)). So the second factor is checked online only, and offline the registered device stands in for it.

**The hub can do the same.** In the DHIS2 source, registering a device is not limited to Android: a country lists the addresses allowed to register, and can limit registration to some user groups. An individual hub fits this better than a facility hub does, since it too is one device with few users.

- **On central:** `oauth2.server.enabled`, `server.base.url` and a permanent signing key in `dhis.conf`. It is off by default. The code is in 2.42 as well as 2.43.
- **Time offline:** the token lasts 30 days by default, renewed at each use. After a longer absence the user logs in again before the laptop can send.
- **Unlocking the laptop:** the hub never sees the password in this login, and today the password opens the encrypted store. It needs an offline code instead. A short one is safe only with a TPM; otherwise it must be a long passphrase.
- **Behind a facility hub:** the facility hub sends changes in the user's name, so it needs its own login for that user.

This is from documentation and source, not tried: no instance at hand had OAuth turned on.

**A smaller step, without changes on central: send only while the user is logged in.** Normally the hub keeps an access token for each user and sends their offline changes by itself. Central refuses such tokens for users with two-factor login. For them the hub would use the login itself instead:

1. The user logs in online with password and code, as on central. The hub fetches their data while that login lasts, one hour by default.
2. Offline, they log in with the password only and work as usual. Their changes wait on the laptop.
3. Back online, they log in with password and code again, and the hub sends what waits.

The difference from OAuth is step 3: with OAuth the laptop sends by itself, without a new code. The price of the smaller step is that nothing is sent or fetched in the background, and changes wait if the user forgets to log in. Today the hub refuses changes that have waited 7 days for a login; outreach may need longer. The study of 4 November describes this step; it is not built.

## Risks that code does not remove

- **Patient data on laptops.** Each individual hub holds everything its user may see at the facility, for a large facility several gigabytes. It is encrypted, but one user's password protects it, and without a TPM a thief can guess offline. Laptops travel and get lost more often than a hub on a wall. Require a TPM, set a short retention, and have the data protection lead agree first.
- **Support.** A country may have tens of facility hubs but hundreds of laptops, each different, often without local IT. Decide who supports them before offering this.
- **Load on central** is not a concern per laptop: about 500 requests in an 8-hour day plus a ping a minute, against about 9400 requests a day for a facility hub with 60 users. This was counted on the small fake central; a real configuration asks for more.

## The installer

One installer, with the choice made in two steps:

1. **The installer asks what the hub is for:** "This facility" or "This PC only". The second skips the firewall rules, the `dhis2.local` line and "Keep this PC awake", and writes different settings. The service, the encryption, the TPM and the upgrades stay the same.
2. **For "This PC only", the hub's set-up page asks where to sync:** "The hub at my facility" or "Central". It can look for `dhis2.local` and suggest the facility hub if it finds one.

The installer already runs unattended (`setup.exe /S`), so an IT team could give the choice as an option when it installs on many PCs.

Changing from one kind to the other later means setting up again, once everything is sent. Switching in place is not worth building at first.

- **Administrator rights** are still needed. An install without them existed until 22 November and was dropped, mainly because that hub could serve only its own PC. For an individual hub that is what is wanted, so it could come back if ministries lock their laptops. It had faults of its own to fix (FINDINGS.md, item 50).
- **Two open items block both kinds:** the code-signing certificate (PENDING.md, item 37) and a run on a real Windows PC (item 15). The certificate matters more here, since individuals install without help and Windows would warn them.

## Order of work

1. Ask the people who requested it: which app, laptop or tablet, one person or a team, one org unit or several.
2. Get the certificate and run the facility hub on a real PC, as already planned.
3. In the facility pilot, record how often the LAN or the router's power fails, and for how long.
4. Build the individual hub with central as its server, with the smaller step for two-factor login. Test it against DHIS2 2.42 and 2.43 and on a real laptop: sleep, changing networks, a week offline.
5. Pilot it with a few outreach workers.
6. Add the facility hub as a server, and pilot it where the LAN is known to fail.

## Decisions

Decided on 22 December 2026:

1. **Both servers are planned for:** central first, then the facility hub.
2. **One PC, not one person.** Anyone assigned to the facility can log in on it, as on a facility hub. It needs no extra code, and saves keep their author.
3. **Members of a group on central may set one up,** with no code by phone. This may be reconsidered later.
4. **A TPM is required** for individual hubs, though it stays optional for facility hubs.
5. **Two-factor login starts with the smaller step:** the hub sends these users' changes only while they are logged in. OAuth may follow where a country turns it on.

**Until this is built:** do not install today's Windows hub on a laptop for a facility that already has a hub. Set-up offers to replace the facility hub, and accepting retires it.
